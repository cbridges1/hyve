package tunnel

import (
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type user struct{}

func (user) KubeUser() string     { return "hyve:alice" }
func (user) KubeGroups() []string { return []string{"hyve:devs", "system:authenticated"} }

// A cluster with no agent connected is reached with its own credentials,
// as the caller.
func TestProxyDirect(t *testing.T) {
	var got *http.Request
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		_, _ = io.WriteString(w, `{"kind":"PodList"}`)
	}))
	defer api.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw})

	reg := &Registry{Client: fake.NewClientBuilder().Build(), Namespace: "hyve-system"}
	p := &Proxy{
		Server:       NewServer(reg, ""),
		Authenticate: func(*http.Request) (Identity, bool) { return user{}, true },
		Direct: func(_ context.Context, id string) (*rest.Config, error) {
			if id != "default.demo" {
				return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, id)
			}
			return &rest.Config{Host: api.URL, BearerToken: "cluster-admin", TLSClientConfig: rest.TLSClientConfig{CAData: ca}}, nil
		},
	}

	req := httptest.NewRequest("GET", "/k8s/clusters/default.demo/api/v1/namespaces/web/pods?limit=5", nil)
	req.Header.Set("Authorization", "Bearer session")
	req.Header.Set("Impersonate-User", "system:admin")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != 200 || got == nil {
		t.Fatalf("code %d: %s", rec.Code, rec.Body)
	}
	if got.URL.Path != "/api/v1/namespaces/web/pods" || got.URL.RawQuery != "limit=5" {
		t.Errorf("forwarded to %s", got.URL)
	}
	if got.Header.Get("Authorization") != "Bearer cluster-admin" {
		t.Errorf("auth = %q: want the cluster's own credentials, not the caller's", got.Header.Get("Authorization"))
	}
	if got.Header.Get("Impersonate-User") != "hyve:alice" || strings.Join(got.Header.Values("Impersonate-Group"), ",") != "hyve:devs,system:authenticated" {
		t.Errorf("impersonating %q %v", got.Header.Get("Impersonate-User"), got.Header.Values("Impersonate-Group"))
	}
	if rec.Header().Get("Content-Security-Policy") != "sandbox; default-src 'none'" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("response headers %v: want it sandboxed", rec.Header())
	}

	// No agent and no direct path: still a 404.
	rec = httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest("GET", "/k8s/clusters/default.other/api", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown cluster: code %d", rec.Code)
	}
}

// Authorize is asked before a cluster is reached, and a pass is reused for
// a while; a refusal reaches nothing.
func TestProxyAuthorize(t *testing.T) {
	reached := 0
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached++
		_, _ = io.WriteString(w, `{}`)
	}))
	defer api.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: api.Certificate().Raw})

	asked := 0
	p := &Proxy{
		Server:       NewServer(&Registry{Client: fake.NewClientBuilder().Build(), Namespace: "hyve-system"}, ""),
		Authenticate: func(*http.Request) (Identity, bool) { return user{}, true },
		Authorize: func(_ context.Context, ident Identity, id string) error {
			asked++
			if id != "default.demo" {
				return apierrors.NewForbidden(schema.GroupResource{Group: "cluster.x-k8s.io", Resource: "clusters"}, id, errors.New("no access"))
			}
			return nil
		},
		Direct: func(_ context.Context, id string) (*rest.Config, error) {
			return &rest.Config{Host: api.URL, TLSClientConfig: rest.TLSClientConfig{CAData: ca}}, nil
		},
	}
	get := func(id string) int {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, httptest.NewRequest("GET", "/k8s/clusters/"+id+"/api", nil))
		return rec.Code
	}
	if code := get("prod.db"); code != http.StatusForbidden || reached != 0 {
		t.Fatalf("refused cluster: code %d, reached %d times", code, reached)
	}
	for range 2 {
		if code := get("default.demo"); code != 200 {
			t.Fatalf("allowed cluster: code %d", code)
		}
	}
	if reached != 2 {
		t.Fatalf("allowed cluster reached %d times", reached)
	}
	if asked != 2 {
		t.Errorf("Authorize asked %d times, want 2 (the pass is reused)", asked)
	}
}
