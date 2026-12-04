package tunnel

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/cbridges1/hyve/internal/audit"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"
)

// Identity is the signed-in user a request runs as on the child cluster.
type Identity interface {
	KubeUser() string
	KubeGroups() []string
}

// Authenticate resolves a request's session; ok false means it has none.
type Authenticate func(r *http.Request) (Identity, bool)

// Proxy serves /k8s/clusters/<id>/... for child clusters: it checks the
// caller's session, then forwards the request through the cluster's agent
// tunnel to its API server, with the agent's "cattle" service account
// impersonating the caller (hyve:<username> and hyve:<group>s), so the
// child's RBAC decides it, as with Rancher's proxy. exec, attach,
// port-forward and watch work: the connection is upgraded end to end.
//
// A cluster whose agent isn't connected (one that can't reach this host:
// push delivery, docs: concepts/delivery) is reached directly instead, when Direct
// gives its credentials: the same impersonation, with them.
//
// Authorize, when set, decides first whether the caller may reach the
// cluster at all, so a child's grants to system:authenticated don't reach
// every hyve user.
type Proxy struct {
	Server       *Server
	Authenticate Authenticate
	// Authorize returns an error when ident may not reach cluster id;
	// apierrors' Forbidden and NotFound become 403 and 404.
	Authorize func(ctx context.Context, ident Identity, id string) error
	// Direct returns a client config for a cluster's API server (its CAPI
	// kubeconfig); nil, or an error, means no direct path.
	Direct func(ctx context.Context, id string) (*rest.Config, error)

	mu         sync.Mutex
	transports map[string]cachedTransport
	allowed    map[string]time.Time
}

// allowTTL is how long an Authorize that passed is trusted for the same
// user, groups and cluster, so a watch or a page of requests doesn't each
// cost a SubjectAccessReview.
const allowTTL = 30 * time.Second

type cachedTransport struct {
	key string
	rt  http.RoundTripper
}

const clustersPrefix = "/k8s/clusters/"

func writeStatus(w http.ResponseWriter, code int, reason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","message":%q,"reason":%q,"code":%d}`, msg, reason, code)
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ident, ok := p.Authenticate(r)
	if !ok {
		writeStatus(w, http.StatusUnauthorized, "Unauthorized", "sign in with 'hyve login' first")
		return
	}
	// A watch, exec or port-forward ends when the session does.
	r, stop := WhileSignedIn(r, func(context.Context) bool {
		_, ok := p.Authenticate(r)
		return ok
	})
	defer stop()
	p.serveAs(w, r, ident)
}

func (p *Proxy) serveAs(w http.ResponseWriter, r *http.Request, ident Identity) {
	rest := strings.TrimPrefix(r.URL.Path, clustersPrefix)
	id, path, _ := strings.Cut(rest, "/")
	w, done := audit.Start(w, r, ident.KubeUser(), ident.KubeGroups(), id)
	defer done()
	if err := p.authorize(r.Context(), ident, id); err != nil {
		switch {
		case apierrors.IsForbidden(err):
			writeStatus(w, http.StatusForbidden, "Forbidden", err.Error())
		case apierrors.IsNotFound(err):
			writeStatus(w, http.StatusNotFound, "NotFound", err.Error())
		default:
			log.Printf("tunnel: authorizing %s for %s: %v", ident.KubeUser(), id, err)
			writeStatus(w, http.StatusInternalServerError, "InternalError", "checking access to the cluster failed")
		}
		return
	}
	agent, err := p.Server.Registry.Get(r.Context(), id)
	if (apierrors.IsNotFound(err) || (err == nil && (agent.Address == "" || !p.Server.Connected(id)))) && p.Direct != nil {
		if cfg, derr := p.Direct(r.Context(), id); derr == nil {
			p.serveDirect(w, r, id, path, ident, cfg)
			return
		} else if !apierrors.IsNotFound(derr) {
			log.Printf("tunnel: direct path to %s: %v", id, derr)
		}
	}
	switch {
	case apierrors.IsNotFound(err):
		writeStatus(w, http.StatusNotFound, "NotFound", fmt.Sprintf("cluster %q isn't known to this hyve host", id))
		return
	case err != nil:
		log.Printf("tunnel: looking up %s: %v", id, err)
		writeStatus(w, http.StatusInternalServerError, "InternalError", "looking up the cluster failed")
		return
	case agent.Address == "" || !p.Server.Connected(id):
		writeStatus(w, http.StatusServiceUnavailable, "ServiceUnavailable", fmt.Sprintf("cluster %s's agent isn't connected", id))
		return
	}
	rt, err := p.transport(agent)
	if err != nil {
		log.Printf("tunnel: transport for %s: %v", id, err)
		writeStatus(w, http.StatusInternalServerError, "InternalError", "the cluster's CA certificate is invalid")
		return
	}
	target := &url.URL{Scheme: "https", Host: agent.Address}
	forward(w, r, id, path, ident, target, rt, "Bearer "+agent.ServiceAccountToken, "through its agent")
}

func (p *Proxy) authorize(ctx context.Context, ident Identity, id string) error {
	if p.Authorize == nil {
		return nil
	}
	key := ident.KubeUser() + "\x00" + strings.Join(ident.KubeGroups(), "\x00") + "\x00\x00" + id
	now := time.Now()
	p.mu.Lock()
	until, ok := p.allowed[key]
	p.mu.Unlock()
	if ok && now.Before(until) {
		return nil
	}
	if err := p.Authorize(ctx, ident, id); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.allowed == nil || len(p.allowed) > 10000 {
		p.allowed = map[string]time.Time{}
	}
	p.allowed[key] = now.Add(allowTTL)
	return nil
}

// SandboxResponse marks a proxied response so a browser never runs it as
// a page of this host: a Service or Pod's own HTML reached through the
// API's proxy subresources would otherwise run on hyve's origin, with the
// signed-in user's session.
func SandboxResponse(resp *http.Response) error {
	resp.Header.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	resp.Header.Set("X-Content-Type-Options", "nosniff")
	return nil
}

// forward sends r to target as ident: the caller's credentials and any
// impersonation it asked for are dropped, auth (if any) is the host's own
// for that cluster, and the caller is impersonated.
func forward(w http.ResponseWriter, r *http.Request, id, path string, ident Identity, target *url.URL, rt http.RoundTripper, auth, via string) {
	out := r.Clone(r.Context())
	out.Header.Del("Authorization")
	out.Header.Del("Cookie")
	for h := range out.Header {
		if strings.HasPrefix(strings.ToLower(h), "impersonate-") {
			out.Header.Del(h)
		}
	}
	if auth != "" {
		out.Header.Set("Authorization", auth)
	}
	out.Header.Set("Impersonate-User", ident.KubeUser())
	for _, g := range ident.KubeGroups() {
		out.Header.Add("Impersonate-Group", g)
	}
	prefix := strings.TrimSuffix(target.Path, "/")
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.URL.Path = prefix + "/" + path
			pr.Out.URL.RawPath = ""
			pr.Out.Host = target.Host
		},
		Transport:      rt,
		FlushInterval:  -1,
		ModifyResponse: SandboxResponse,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			log.Printf("tunnel: proxying %s %s to %s: %v", r.Method, r.URL.Path, id, err)
			writeStatus(w, http.StatusBadGateway, "BadGateway", fmt.Sprintf("cluster %s's API didn't respond %s", id, via))
		},
	}
	rp.ServeHTTP(w, out)
}

// serveDirect proxies to a cluster's API server with its own credentials
// (rest.TransportFor adds them), impersonating the caller.
func (p *Proxy) serveDirect(w http.ResponseWriter, r *http.Request, id, path string, ident Identity, cfg *rest.Config) {
	target, err := url.Parse(cfg.Host)
	if err != nil || target.Host == "" {
		writeStatus(w, http.StatusInternalServerError, "InternalError", fmt.Sprintf("cluster %s's kubeconfig has no usable server", id))
		return
	}
	rt, err := p.directTransport(id, cfg)
	if err != nil {
		log.Printf("tunnel: direct transport for %s: %v", id, err)
		writeStatus(w, http.StatusInternalServerError, "InternalError", "the cluster's kubeconfig is invalid")
		return
	}
	forward(w, r, id, path, ident, target, rt, "", "directly")
}

func (p *Proxy) directTransport(id string, cfg *rest.Config) (http.RoundTripper, error) {
	h := sha256.New()
	for _, b := range [][]byte{[]byte(cfg.Host), cfg.CAData, cfg.CertData, cfg.KeyData, []byte(cfg.BearerToken)} {
		h.Write(b)
		h.Write([]byte{0})
	}
	key := string(h.Sum(nil))
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.transports == nil {
		p.transports = map[string]cachedTransport{}
	}
	if c, ok := p.transports["direct/"+id]; ok && c.key == key {
		return c.rt, nil
	}
	c := rest.CopyConfig(cfg)
	// Upgrades (exec, port-forward) need HTTP/1.1.
	c.NextProtos = []string{"http/1.1"}
	c.Timeout = 0
	rt, err := rest.TransportFor(c)
	if err != nil {
		return nil, err
	}
	p.transports["direct/"+id] = cachedTransport{key: key, rt: rt}
	return rt, nil
}

// transport returns an HTTP/1.1 transport that dials through the cluster's
// tunnel and trusts its CA, rebuilt when the agent reports new details.
func (p *Proxy) transport(a *Agent) (http.RoundTripper, error) {
	sum := sha256.Sum256(append([]byte(a.Address+"\x00"), a.CACert...))
	key := string(sum[:])
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.transports == nil {
		p.transports = map[string]cachedTransport{}
	}
	if c, ok := p.transports[a.ClusterID]; ok && c.key == key {
		return c.rt, nil
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(a.CACert) {
		return nil, errors.New("no certificates in the agent's CA")
	}
	dial := p.Server.Dialer(a.ClusterID)
	rt := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dial(ctx, network, addr)
		},
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}},
		// Upgrades (exec, port-forward) need HTTP/1.1.
		ForceAttemptHTTP2:     false,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 0,
		MaxIdleConnsPerHost:   20,
	}
	p.transports[a.ClusterID] = cachedTransport{key: key, rt: rt}
	return rt, nil
}

// AdminConfig reaches child cluster id as the host itself, not as a user:
// through its agent's tunnel with the agent's service account, or
// directly with its CAPI kubeconfig when the agent isn't connected. It's
// for what the host does on a user's behalf after checking they may (the
// kubectl shell's pod); never hand it to a user's request.
func (p *Proxy) AdminConfig(ctx context.Context, id string) (*rest.Config, error) {
	agent, err := p.Server.Registry.Get(ctx, id)
	if err == nil && agent.Address != "" && p.Server.Connected(id) {
		dial := p.Server.Dialer(id)
		return &rest.Config{
			Host:            "https://" + agent.Address,
			BearerToken:     agent.ServiceAccountToken,
			TLSClientConfig: rest.TLSClientConfig{CAData: agent.CACert, NextProtos: []string{"http/1.1"}},
			Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return dial(ctx, network, addr)
			},
		}, nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	if p.Direct != nil {
		cfg, derr := p.Direct(ctx, id)
		if derr == nil {
			return cfg, nil
		}
		if !apierrors.IsNotFound(derr) {
			return nil, derr
		}
	}
	if err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("cluster %s's agent isn't connected", id)
}
