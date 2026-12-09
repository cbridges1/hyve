package signin

import (
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// The UI's session is a cookie, so its script never holds the token. Two
// rules keep another site from using it: the cookie is SameSite=Strict, and
// a request it authenticates must carry UIHeader unless it's a read. A
// cross-site page can't add that header without a CORS preflight, which
// the host never answers.
const (
	SessionCookie = "hyve_session"
	UIHeader      = "X-Hyve-UI"
)

// fromUI reports whether r carries UIHeader.
func fromUI(r *http.Request) bool { return r.Header.Get(UIHeader) != "" }

func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// sessionToken returns the request's session: its bearer token, else the
// UI's cookie. ok is false for a cookie on a write without UIHeader.
func sessionToken(r *http.Request) (token string, ok bool) {
	if t := bearer(r); t != "" {
		return t, true
	}
	c, err := r.Cookie(SessionCookie)
	if err != nil || c.Value == "" {
		return "", true
	}
	if !safeMethod(r.Method) && !fromUI(r) {
		return "", false
	}
	// A WebSocket (the UI's shell into a pod) can't carry UIHeader, and
	// browsers send cookies on cross-site WebSocket handshakes more often
	// than on other requests: accept the cookie only from this host's own
	// pages.
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") && !sameOrigin(r) {
		return "", false
	}
	return c.Value, true
}

// sameOrigin reports whether the request's Origin is this host.
func sameOrigin(r *http.Request) bool {
	o, err := url.Parse(r.Header.Get("Origin"))
	if err != nil || o.Host == "" {
		return false
	}
	return strings.EqualFold(o.Host, r.Host)
}

// secure reports whether the browser reached the host over HTTPS, itself
// or through a TLS-terminating proxy.
func secure(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

// setSessionCookie keeps token until expiresAt: the longest the session
// could last (Store.cookieUntil), since its end moves while it's used.
func setSessionCookie(w http.ResponseWriter, r *http.Request, token string, expiresAt time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    token,
		Path:     "/",
		Expires:  expiresAt,
		HttpOnly: true,
		Secure:   secure(r),
		SameSite: http.SameSiteStrictMode,
	})
}

func clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	if _, err := r.Cookie(SessionCookie); err != nil {
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookie,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   secure(r),
		SameSite: http.SameSiteStrictMode,
	})
}

// MeResponse is GET /v1/me: who the session belongs to.
type MeResponse struct {
	Username string   `json:"username"`
	Groups   []string `json:"groups"`
	Version  string   `json:"version"`
	// AutoSignIn: this host signs browsers on its machine in without a
	// password (local mode), so signing out means nothing.
	AutoSignIn bool `json:"autoSignIn,omitempty"`
	// Kind is the session's: "" (a sign-in), "token" (an API token) or
	// "federated" (a CI job's).
	Kind      string `json:"kind,omitempty"`
	ExpiresAt string `json:"expiresAt,omitempty"`
	// Provider is "oidc" for a user who signs in through single sign-on,
	// and so has no password to change.
	Provider string `json:"provider,omitempty"`
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	groups := ident.Groups
	if groups == nil {
		groups = []string{}
	}
	me := MeResponse{Username: ident.Username, Groups: groups, Version: s.Version, AutoSignIn: s.LocalUser != "", Kind: ident.Kind}
	if !ident.ExpiresAt.IsZero() {
		me.ExpiresAt = ident.ExpiresAt.Format(time.RFC3339)
	}
	if u, err := s.Store.getUser(r.Context(), ident.Username); err == nil {
		me.Provider = u.Spec.Provider
	}
	writeJSON(w, http.StatusOK, me)
}

// handleLocalSession signs the browser in as LocalUser without a password,
// for local mode, where the host is published on 127.0.0.1 only and
// anything that can reach it can already use Docker, which is more than
// hyve's admin. Two checks keep web pages out, the only callers a password
// stopped there:
//
//   - UIHeader is required, which a cross-site page can't add without a
//     CORS preflight the host never answers.
//   - The Host header must be a loopback address, so a site whose name
//     resolves to 127.0.0.1 (DNS rebinding) is refused.
func (s *Server) handleLocalSession(w http.ResponseWriter, r *http.Request) {
	if s.LocalUser == "" {
		writeError(w, http.StatusNotFound, "NotFound", "this host doesn't sign browsers in without a password")
		return
	}
	if !fromUI(r) {
		writeError(w, http.StatusForbidden, "Forbidden", "missing the "+UIHeader+" header")
		return
	}
	if !loopbackHost(r.Host) {
		writeError(w, http.StatusForbidden, "Forbidden", "signing in without a password only works at 127.0.0.1 or localhost")
		return
	}
	token, _, err := s.Store.NewSession(r.Context(), Identity{Username: s.LocalUser})
	if err != nil {
		log.Printf("signin: local session for %s: %v", s.LocalUser, err)
		writeError(w, http.StatusInternalServerError, "ServerError", "couldn't start a session")
		return
	}
	setSessionCookie(w, r, token, s.Store.cookieUntil())
	ident, err := s.Store.Lookup(r.Context(), token)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "ServerError", "couldn't start a session")
		return
	}
	groups := ident.Groups
	if groups == nil {
		groups = []string{}
	}
	writeJSON(w, http.StatusCreated, MeResponse{Username: ident.Username, Groups: groups, Version: s.Version, AutoSignIn: true})
}

// loopbackHost reports whether a Host header names this machine: localhost
// or a loopback IP, with or without a port.
func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// UISessionResponse is POST /v1/ui-sessions: a new session for the
// browser.
type UISessionResponse struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expiresAt"`
}

// handleNewUISession lets the CLI (`hyve ui`) sign the browser in as the
// same user. Only a bearer token can ask: the browser's own session can't
// mint more.
func (s *Server) handleNewUISession(w http.ResponseWriter, r *http.Request) {
	if bearer(r) == "" {
		writeError(w, http.StatusUnauthorized, "Unauthorized", ErrInvalidSession.Error())
		return
	}
	ident, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	token, expiresAt, err := s.Store.NewSession(r.Context(), ident)
	if errors.Is(err, ErrInvalidSession) {
		writeError(w, http.StatusUnauthorized, "Unauthorized", err.Error())
		return
	}
	if err != nil {
		log.Printf("signin: UI session for %s: %v", ident.Username, err)
		writeError(w, http.StatusInternalServerError, "ServerError", "couldn't start a session")
		return
	}
	writeJSON(w, http.StatusCreated, UISessionResponse{Token: token, ExpiresAt: expiresAt.Format(time.RFC3339)})
}

// handleCLISession is the browser half of `hyve login`: the CLI sign-in
// page (signed in with the UI's cookie) asks for a new session for the
// CLI, as the same user, and hands it to the CLI encrypted to the CLI's
// key. Only the UI can ask: a cross-site page can't add UIHeader.
func (s *Server) handleCLISession(w http.ResponseWriter, r *http.Request) {
	if !fromUI(r) || bearer(r) != "" {
		writeError(w, http.StatusForbidden, "Forbidden", "only the sign-in page can start a CLI session")
		return
	}
	ident, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	token, expiresAt, err := s.Store.NewSession(r.Context(), ident)
	if errors.Is(err, ErrInvalidSession) {
		writeError(w, http.StatusUnauthorized, "Unauthorized", err.Error())
		return
	}
	if err != nil {
		log.Printf("signin: CLI session for %s: %v", ident.Username, err)
		writeError(w, http.StatusInternalServerError, "ServerError", "couldn't start a session")
		return
	}
	writeJSON(w, http.StatusCreated, UISessionResponse{Token: token, ExpiresAt: expiresAt.Format(time.RFC3339)})
}

// handleUISession turns a session from `hyve ui` (passed to the page in
// the URL's fragment, which never reaches a server) into the UI's cookie.
func (s *Server) handleUISession(w http.ResponseWriter, r *http.Request) {
	if !fromUI(r) {
		writeError(w, http.StatusForbidden, "Forbidden", "missing the "+UIHeader+" header")
		return
	}
	addrKey := "addr:" + s.clientAddr(r)
	if s.addrLimit.Blocked(addrKey) {
		writeError(w, http.StatusTooManyRequests, "TooManyRequests", "too many failed sign-ins; try again later")
		return
	}
	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "InvalidBodyContent", "the request body isn't valid JSON")
		return
	}
	ident, err := s.Store.Lookup(r.Context(), req.Token)
	if err != nil {
		if !errors.Is(err, ErrInvalidSession) {
			log.Printf("signin: session lookup: %v", err)
		}
		s.addrLimit.Fail(addrKey)
		writeError(w, http.StatusUnauthorized, "Unauthorized", ErrInvalidSession.Error())
		return
	}
	setSessionCookie(w, r, req.Token, s.Store.cookieUntil())
	writeJSON(w, http.StatusOK, MeResponse{Username: ident.Username, Groups: ident.Groups, Version: s.Version})
}
