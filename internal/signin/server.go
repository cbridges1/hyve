package signin

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"

	hyvev1alpha1 "github.com/cbridges1/hyve/internal/apis/hyve/v1alpha1"
	"github.com/cbridges1/hyve/internal/email"
	"github.com/cbridges1/hyve/internal/settings"
)

// LocalProviderType is the password provider's type, named as Rancher
// names its own.
const LocalProviderType = "localProvider"

// Server serves the sign-in API and the /k8s/clusters/local proxy.
type Server struct {
	Store *Store
	// Proxy forwards /k8s/clusters/local to the management cluster's API.
	Proxy http.Handler
	// Version is reported by /v1-public/hyve.
	Version string
	// Routes, if set, adds more routes: the agent tunnel and the
	// child-cluster proxy.
	Routes func(*http.ServeMux)
	// UI, if set, serves hyve's own UI at / (everything no other route
	// takes).
	UI http.Handler
	// LocalUser, if set, is who a browser on this machine is signed in as
	// without a password (local mode; see handleLocalSession).
	LocalUser string
	// OIDC, if set, signs users in through the identity provider the
	// install configures (the chart's auth.oidc). Without it there may be
	// one from the Settings page; see oidc.
	OIDC *OIDC
	// NoPasswords is the install's setting for password sign-in (the
	// chart's auth.passwords=false): off, beside single sign-on, unless the
	// Settings page turns it back on.
	NoPasswords bool
	// PublicURL is the host's address as browsers reach it, for links in
	// email (a password reset's). Without it, emails carry only the code.
	PublicURL string
	// Mailer, if set, sends email instead of SMTP (tests).
	Mailer func(ctx context.Context, settings email.Settings, to string, tmpl email.Template, data any) error

	// TrustedProxies are the addresses of proxies in front of the host
	// (an ingress, a tunnel) whose X-Forwarded-For is believed, so limits
	// and sessions see the real client, not the proxy.
	TrustedProxies []netip.Prefix
	// Settings, if set, are the trusted proxies and public URL instead
	// (the Settings page's, or the install's).
	Settings *settings.Live

	userLimit *limiter
	userTotal *limiter
	addrLimit *limiter
	nsCache   namespacesCache
	ci        ciVerifier
	sso       ssoCache
}

// NewServer returns a Server with limits on failed sign-ins, each over 15
// minutes and locking out for 15: 5 for a user from one client address
// (so someone else's guesses don't lock a user out everywhere), 50 for a
// user from anywhere, and 20 from one client address.
func NewServer(store *Store, proxy http.Handler, version string) *Server {
	return &Server{
		Store:     store,
		Proxy:     proxy,
		Version:   version,
		userLimit: newLimiter(5, 15*time.Minute, 15*time.Minute),
		userTotal: newLimiter(50, 15*time.Minute, 15*time.Minute),
		addrLimit: newLimiter(20, 15*time.Minute, 15*time.Minute),
	}
}

// userBlocked, userFailed and userSucceeded apply both per-user limits:
// key is the user's, addr the client's.
func (s *Server) userBlocked(key, addr string) bool {
	return s.userLimit.Blocked(key+"|"+addr) || s.userTotal.Blocked(key)
}

func (s *Server) userFailed(key, addr string) {
	s.userLimit.Fail(key + "|" + addr)
	s.userTotal.Fail(key)
}

func (s *Server) userSucceeded(key, addr string) {
	s.userLimit.Succeed(key + "|" + addr)
}

// Handler returns the HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ping", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("pong"))
	})
	mux.HandleFunc("GET /v1-public/hyve", s.handleInfo)
	mux.HandleFunc("GET /v1-public/authproviders", s.handleProviders)
	mux.HandleFunc("GET /v1-public/auth-methods", s.handleAuthMethods)
	mux.HandleFunc("GET /v1-public/oidc/start", s.handleOIDCStart)
	mux.HandleFunc("GET /v1-public/oidc/callback", s.handleOIDCCallback)
	mux.HandleFunc("POST /v1/cli-sessions", s.handleCLISession)
	mux.HandleFunc("POST /v1-public/login", s.handleLogin)
	mux.HandleFunc("POST /v1/logout", s.handleLogout)
	mux.HandleFunc("GET /v1/me", s.handleMe)
	mux.HandleFunc("GET /v1/namespaces", s.handleNamespaces)
	mux.HandleFunc("POST /v1/ui-sessions", s.handleNewUISession)
	mux.HandleFunc("POST /v1-public/ui-session", s.handleUISession)
	mux.HandleFunc("POST /v1-public/local-session", s.handleLocalSession)
	mux.HandleFunc("PUT /v1/users/{name}/password", s.handleSetPassword)
	mux.HandleFunc("GET /v1/tokens", s.handleListTokens)
	mux.HandleFunc("POST /v1/tokens", s.handleCreateToken)
	mux.HandleFunc("DELETE /v1/tokens/{user}/{name}", s.handleRevokeToken)
	mux.HandleFunc("GET /v1/sessions", s.handleListSessions)
	mux.HandleFunc("DELETE /v1/sessions/{user}", s.handleRevokeSessions)
	mux.HandleFunc("DELETE /v1/sessions/{user}/{id}", s.handleRevokeSession)
	mux.HandleFunc("POST /v1-public/ci-login", s.handleCILogin)
	mux.HandleFunc("POST /v1/users/{name}/invite", s.handleInvite)
	mux.HandleFunc("POST /v1-public/password-reset", s.handleResetRequest)
	mux.HandleFunc("POST /v1-public/password-reset/confirm", s.handleResetConfirm)
	mux.HandleFunc("GET /v1/settings/email", s.handleGetEmailSettings)
	mux.HandleFunc("PUT /v1/settings/email", s.handleUpdateEmailSettings)
	mux.HandleFunc("POST /v1/settings/email/test", s.handleTestEmail)
	mux.HandleFunc("GET /v1/settings/signin", s.handleGetSigninSettings)
	mux.HandleFunc("PUT /v1/settings/signin", s.handleUpdateSigninSettings)
	mux.HandleFunc("GET /v1/settings/host", s.handleGetHostSettings)
	mux.HandleFunc("PUT /v1/settings/host", s.handleUpdateHostSettings)
	mux.HandleFunc("GET /v1/settings/sso", s.handleGetSSOSettings)
	mux.HandleFunc("PUT /v1/settings/sso", s.handleUpdateSSOSettings)
	if s.Proxy != nil {
		mux.Handle("/k8s/clusters/local/", s.Proxy)
		mux.Handle("/k8s/clusters/local", s.Proxy)
	}
	if s.Routes != nil {
		s.Routes(mux)
	}
	if s.UI != nil {
		mux.Handle("/", s.UI)
	}
	return s.withClient(mux)
}

type apiError struct {
	Type    string `json:"type"`
	Status  int    `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(apiError{Type: "error", Status: status, Code: code, Message: message})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// handleInfo lets the CLI check that a URL is a hyve host.
func (s *Server) handleInfo(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"kind": "hyve-host", "version": s.Version})
}

func (s *Server) handleProviders(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"type": "collection",
		"data": []map[string]string{{"id": "local", "type": LocalProviderType}},
	})
}

// LoginRequest is the body of POST /v1-public/login: Rancher's basic-login
// fields, plus NewPassword for a User that must change its password.
type LoginRequest struct {
	Type         string `json:"type"`
	Username     string `json:"username"`
	Password     string `json:"password"`
	NewPassword  string `json:"newPassword,omitempty"`
	ResponseType string `json:"responseType,omitempty"`
}

// LoginResponse is Rancher's login response shape.
type LoginResponse struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expiresAt"`
	UserID    string `json:"userId"`
	ID        string `json:"id"`
	BaseType  string `json:"baseType"`
	Type      string `json:"type"`
}

// clientAddr is the address a request came from: the connection's, or,
// when that's a trusted proxy, the nearest untrusted address in
// X-Forwarded-For (later entries are added by nearer proxies; earlier ones
// are whatever the client sent).
func (s *Server) clientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if !s.trusted(host) {
		return host
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		h := strings.TrimSpace(hops[i])
		if _, err := netip.ParseAddr(h); err != nil {
			break
		}
		if !s.trusted(h) {
			return h
		}
		host = h
	}
	return host
}

// trustedProxies are the proxies whose X-Forwarded-For is believed.
func (s *Server) trustedProxies() []netip.Prefix {
	if s.Settings != nil {
		return s.Settings.Current().Prefixes(settings.TrustedProxies)
	}
	return s.TrustedProxies
}

// publicURL is the host's address as browsers reach it, or "".
func (s *Server) publicURL() string {
	if s.Settings != nil {
		return s.Settings.Current().String(settings.PublicURL)
	}
	return s.PublicURL
}

func (s *Server) trusted(addr string) bool {
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return false
	}
	for _, p := range s.trustedProxies() {
		if p.Contains(ip.Unmap()) {
			return true
		}
	}
	return false
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req LoginRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "InvalidBodyContent", "the request body isn't valid JSON")
		return
	}
	if req.Type != "" && req.Type != LocalProviderType {
		writeError(w, http.StatusBadRequest, "InvalidFormat", "unsupported auth provider "+req.Type)
		return
	}
	if s.passwordsOff(r.Context()) {
		writeError(w, http.StatusForbidden, "PasswordsDisabled", "password sign-in is turned off on this host; use single sign-on")
		return
	}
	if req.ResponseType == "cookie" && !fromUI(r) {
		writeError(w, http.StatusForbidden, "Forbidden", "missing the "+UIHeader+" header")
		return
	}
	// An email address signs in as its user, under that user's lockout.
	name, err := s.Store.LoginName(r.Context(), req.Username)
	if err != nil {
		log.Printf("signin: finding the user for a sign-in: %v", err)
		writeError(w, http.StatusInternalServerError, "ServerError", "sign-in failed")
		return
	}
	req.Username = name
	addr := s.clientAddr(r)
	userKey, addrKey := "user:"+req.Username, "addr:"+addr
	if s.userBlocked(userKey, addr) || s.addrLimit.Blocked(addrKey) {
		writeError(w, http.StatusTooManyRequests, "TooManyRequests", "too many failed sign-ins; try again later")
		return
	}

	token, expiresAt, err := s.Store.Login(r.Context(), req.Username, req.Password, req.NewPassword)
	switch {
	case errors.Is(err, ErrInvalidCredentials):
		s.userFailed(userKey, addr)
		s.addrLimit.Fail(addrKey)
		writeError(w, http.StatusUnauthorized, "Unauthorized", ErrInvalidCredentials.Error())
		return
	case errors.Is(err, ErrMustChangePassword):
		writeError(w, http.StatusForbidden, "MustChangePassword", "the password must be changed before signing in")
		return
	case errors.Is(err, ErrInvalidNewPassword):
		writeError(w, http.StatusUnprocessableEntity, "InvalidPassword", err.Error())
		return
	case err != nil:
		log.Printf("signin: login for %q: %v", req.Username, err)
		writeError(w, http.StatusInternalServerError, "ServerError", "sign-in failed")
		return
	}
	s.userSucceeded(userKey, addr)
	s.addrLimit.Succeed(addrKey)
	if req.NewPassword != "" {
		s.notify(s.userEmail(r.Context(), req.Username), email.TemplatePasswordChanged, email.PasswordChangedData{Username: req.Username})
	}

	id, _, _ := parseSessionToken(token)
	if req.ResponseType == "cookie" {
		// The UI: the session goes in a cookie script can't read.
		setSessionCookie(w, r, token, s.Store.cookieUntil())
		token = ""
	}
	writeJSON(w, http.StatusCreated, LoginResponse{
		Token:     token,
		ExpiresAt: expiresAt.Format(time.RFC3339),
		UserID:    req.Username,
		ID:        SessionPrefix + id,
		BaseType:  "token",
		Type:      "token",
	})
}

// bearer returns the request's bearer token, or "".
func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (Identity, bool) {
	token, ok := sessionToken(r)
	if !ok {
		writeError(w, http.StatusForbidden, "Forbidden", "missing the "+UIHeader+" header")
		return Identity{}, false
	}
	ident, err := s.Store.Lookup(r.Context(), token)
	if err != nil {
		if !errors.Is(err, ErrInvalidSession) {
			log.Printf("signin: session lookup: %v", err)
		}
		writeError(w, http.StatusUnauthorized, "Unauthorized", ErrInvalidSession.Error())
		return Identity{}, false
	}
	return ident, true
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	token, ok := sessionToken(r)
	if !ok {
		writeError(w, http.StatusForbidden, "Forbidden", "missing the "+UIHeader+" header")
		return
	}
	clearSessionCookie(w, r)
	if err := s.Store.Logout(r.Context(), token); err != nil && !errors.Is(err, ErrInvalidSession) {
		log.Printf("signin: logout: %v", err)
		writeError(w, http.StatusInternalServerError, "ServerError", "sign-out failed")
		return
	}
	w.WriteHeader(http.StatusOK)
}

// SetPasswordRequest is the body of PUT /v1/users/{name}/password.
type SetPasswordRequest struct {
	CurrentPassword string `json:"currentPassword,omitempty"`
	NewPassword     string `json:"newPassword"`
}

// handleSetPassword changes a password. Users change their own with their
// current password. Changing someone else's needs the Kubernetes right to
// update the users/password subresource of that User, checked with a
// SubjectAccessReview as the caller, and signs that user out everywhere.
func (s *Server) handleSetPassword(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	name := r.PathValue("name")
	var req SetPasswordRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "InvalidBodyContent", "the request body isn't valid JSON")
		return
	}
	if err := ValidatePassword(req.NewPassword); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "InvalidPassword", err.Error())
		return
	}

	keep := ""
	if name == ident.Username {
		if _, err := s.Store.checkPassword(r.Context(), name, req.CurrentPassword); err != nil {
			writeError(w, http.StatusForbidden, "Forbidden", "the current password is wrong")
			return
		}
		keep = ident.SessionID
	} else {
		allowed, err := s.canSetPassword(r.Context(), ident, name)
		if err != nil {
			log.Printf("signin: access review for %s setting %s's password: %v", ident.Username, name, err)
			writeError(w, http.StatusInternalServerError, "ServerError", "couldn't check permissions")
			return
		}
		if !allowed {
			writeError(w, http.StatusForbidden, "Forbidden", "you can't change this user's password")
			return
		}
	}
	// A user from the identity provider has no password, and giving it one
	// would let it sign in around the provider.
	if u, err := s.Store.getUser(r.Context(), name); err == nil && u.Spec.Provider != "" {
		writeError(w, http.StatusConflict, "SingleSignOn", name+" signs in through single sign-on and has no password")
		return
	}

	if err := s.Store.SetPassword(r.Context(), name, req.NewPassword); err != nil {
		if apierrors.IsNotFound(err) {
			writeError(w, http.StatusNotFound, "NotFound", "no such user")
			return
		}
		log.Printf("signin: setting %s's password: %v", name, err)
		writeError(w, http.StatusInternalServerError, "ServerError", "couldn't set the password")
		return
	}
	if err := s.Store.RevokeSessions(r.Context(), name, keep); err != nil {
		log.Printf("signin: revoking %s's sessions: %v", name, err)
	}
	s.notify(s.userEmail(r.Context(), name), email.TemplatePasswordChanged, email.PasswordChangedData{Username: name})
	w.WriteHeader(http.StatusOK)
}

func (s *Server) canSetPassword(ctx context.Context, ident Identity, name string) (bool, error) {
	sar := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:   ident.KubeUser(),
			Groups: ident.KubeGroups(),
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Group:       hyvev1alpha1.GroupVersion.Group,
				Version:     hyvev1alpha1.GroupVersion.Version,
				Resource:    "users",
				Subresource: "password",
				Verb:        "update",
				Name:        name,
			},
		},
	}
	if err := s.Store.Client.Create(ctx, sar); err != nil {
		return false, err
	}
	return sar.Status.Allowed, nil
}

// RunSessionCleanup deletes expired sessions and password-reset codes
// every interval until ctx ends.
func (s *Server) RunSessionCleanup(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.Store.DeleteExpiredSessions(ctx); err != nil {
				log.Printf("signin: deleting expired sessions: %v", err)
			}
			if err := s.Store.DeleteExpiredResetCodes(ctx); err != nil {
				log.Printf("signin: deleting expired reset codes: %v", err)
			}
		}
	}
}

// SessionIdentity resolves a request's hyve session, for other handlers on
// the host; ok is false when it has no valid one.
func (s *Server) SessionIdentity(r *http.Request) (Identity, bool) {
	token, ok := sessionToken(r)
	if !ok || !IsSessionToken(token) {
		return Identity{}, false
	}
	ident, err := s.Store.Lookup(r.Context(), token)
	if err != nil {
		if !errors.Is(err, ErrInvalidSession) {
			log.Printf("signin: session lookup: %v", err)
		}
		return Identity{}, false
	}
	return ident, true
}
