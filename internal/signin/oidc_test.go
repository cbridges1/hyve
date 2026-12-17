package signin

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyvev1alpha1 "github.com/cbridges1/hyve/internal/apis/hyve/v1alpha1"
)

// fakeIdP is an OpenID Connect provider that signs in whoever claims says.
type fakeIdP struct {
	*httptest.Server
	key    *rsa.PrivateKey
	claims map[string]any
	nonce  string // from the last authorization request
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	idp := &fakeIdP{key: key}
	mux := http.NewServeMux()
	idp.Server = httptest.NewServer(mux)
	t.Cleanup(idp.Close)
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                idp.URL,
			"authorization_endpoint":                idp.URL + "/authorize",
			"token_endpoint":                        idp.URL + "/token",
			"jwks_uri":                              idp.URL + "/jwks",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		if r.Form.Get("code") != "good-code" || r.Form.Get("code_verifier") == "" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		c := map[string]any{"iss": idp.URL, "aud": "hyve", "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "nonce": idp.nonce}
		for k, v := range idp.claims {
			c[k] = v
		}
		payload, _ := json.Marshal(c)
		signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
		require.NoError(t, err)
		jws, err := signer.Sign(payload)
		require.NoError(t, err)
		idt, _ := jws.CompactSerialize()
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": idt, "expires_in": 3600})
	})
	return idp
}

// signInWith runs a whole sign-in against srv and returns the callback's
// response.
func signInWith(t *testing.T, srv *httptest.Server, idp *fakeIdP, code string) *http.Response {
	t.Helper()
	c := srv.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Get(srv.URL + "/v1-public/oidc/start?redirect=" + url.QueryEscape("/clusters"))
	require.NoError(t, err)
	require.Equal(t, http.StatusFound, resp.StatusCode)
	auth, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(auth.String(), idp.URL+"/authorize"), auth.String())
	q := auth.Query()
	assert.Equal(t, "S256", q.Get("code_challenge_method"))
	assert.Equal(t, srv.URL+"/v1-public/oidc/callback", q.Get("redirect_uri"))
	idp.nonce = q.Get("nonce")

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1-public/oidc/callback?"+url.Values{"code": {code}, "state": {q.Get("state")}}.Encode(), nil)
	for _, ck := range resp.Cookies() {
		req.AddCookie(ck)
	}
	out, err := c.Do(req)
	require.NoError(t, err)
	return out
}

func oidcSessionCookie(resp *http.Response) string {
	for _, c := range resp.Cookies() {
		if c.Name == SessionCookie && c.Value != "" {
			return c.Value
		}
	}
	return ""
}

func newOIDCHost(t *testing.T, cfg OIDCConfig) (*httptest.Server, *Store, *fakeIdP) {
	t.Helper()
	ts, store, idp, _ := newOIDCServer(t, cfg, nil)
	return ts, store, idp
}

// newOIDCServer is newOIDCHost with allow deciding SubjectAccessReviews,
// and the Server too.
func newOIDCServer(t *testing.T, cfg OIDCConfig, allow func(*authorizationv1.SubjectAccessReview) bool) (*httptest.Server, *Store, *fakeIdP, *Server) {
	t.Helper()
	store, _ := newStore(t, allow)
	idp := newFakeIdP(t)
	srv := NewServer(store, nil, "test")
	ts := httptest.NewServer(nil)
	t.Cleanup(ts.Close)
	cfg.Issuer, cfg.ClientID, cfg.PublicURL = idp.URL, "hyve", ts.URL
	srv.OIDC = &OIDC{Config: cfg, Store: store}
	ts.Config.Handler = srv.Handler()
	return ts, store, idp, srv
}

func TestOIDCSignIn(t *testing.T) {
	ts, store, idp := newOIDCHost(t, OIDCConfig{DisplayName: "Keycloak"})
	ctx := context.Background()
	addUser(t, store, "alice", "a-password-long-enough")

	idp.claims = map[string]any{"sub": "u-1", "preferred_username": "Alice", "email": "alice@example.com", "name": "Alice A", "groups": []string{"ops", "dev"}}
	resp := signInWith(t, ts, idp, "good-code")
	require.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Equal(t, "/clusters", resp.Header.Get("Location"))
	token := oidcSessionCookie(resp)
	require.NotEmpty(t, token)

	// "alice" is a password user already, so the newcomer is alice-2,
	// with the provider's groups on the session.
	ident, err := store.Lookup(ctx, token)
	require.NoError(t, err)
	assert.Equal(t, "alice-2", ident.Username)
	assert.ElementsMatch(t, []string{"ops", "dev"}, ident.Groups)
	var u hyvev1alpha1.User
	require.NoError(t, store.Client.Get(ctx, client.ObjectKey{Name: "alice-2"}, &u))
	assert.Equal(t, ProviderOIDC, u.Spec.Provider)
	assert.Equal(t, "u-1", u.Spec.Subject)
	assert.Equal(t, "Alice A", u.Spec.DisplayName)
	assert.Empty(t, u.Spec.Groups, "groups stay on the session")

	// Signing in again finds the same User, with this sign-in's groups.
	idp.claims["groups"] = []string{"ops"}
	resp = signInWith(t, ts, idp, "good-code")
	ident, err = store.Lookup(ctx, oidcSessionCookie(resp))
	require.NoError(t, err)
	assert.Equal(t, "alice-2", ident.Username)
	assert.Equal(t, []string{"ops"}, ident.Groups)

	// A session for the CLI keeps the provider's groups.
	cli, _, err := store.NewSession(ctx, ident)
	require.NoError(t, err)
	ci, err := store.Lookup(ctx, cli)
	require.NoError(t, err)
	assert.Equal(t, []string{"ops"}, ci.Groups)

	// A disabled User is refused.
	require.NoError(t, store.Client.Get(ctx, client.ObjectKey{Name: "alice-2"}, &u))
	u.Spec.Disabled = true
	require.NoError(t, store.Client.Update(ctx, &u))
	resp = signInWith(t, ts, idp, "good-code")
	assert.Empty(t, oidcSessionCookie(resp))
	assert.Contains(t, resp.Header.Get("Location"), "/login?")

	// The code must be the provider's.
	idp.claims["sub"] = "u-2"
	resp = signInWith(t, ts, idp, "forged")
	assert.Empty(t, oidcSessionCookie(resp))
}

// A newcomer never gets a reserved name, or one whose deleted User left
// grants behind: they'd inherit them.
func TestOIDCNewUserAvoidsBoundNames(t *testing.T) {
	ts, store, idp := newOIDCHost(t, OIDCConfig{})
	ctx := context.Background()
	require.NoError(t, store.Client.Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "old-bob", Namespace: "prod"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "admin"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: "hyve:bob"}},
	}))
	for sub, want := range map[string]string{"admin": "admin-2", "bob": "bob-2", "carol": "carol"} {
		idp.claims = map[string]any{"sub": "s-" + sub, "preferred_username": sub, "email": sub + "@example.com"}
		ident, err := store.Lookup(ctx, oidcSessionCookie(signInWith(t, ts, idp, "good-code")))
		require.NoError(t, err)
		assert.Equal(t, want, ident.Username, sub)
	}
}

func TestOIDCAllowedDomainsAndGroups(t *testing.T) {
	ts, _, idp := newOIDCHost(t, OIDCConfig{AllowedDomains: []string{"example.com"}, AllowedGroups: []string{"hyve-users"}})

	idp.claims = map[string]any{"sub": "x", "email": "x@elsewhere.org", "groups": []string{"hyve-users"}}
	resp := signInWith(t, ts, idp, "good-code")
	assert.Empty(t, oidcSessionCookie(resp))
	assert.Contains(t, resp.Header.Get("Location"), "domain")

	idp.claims = map[string]any{"sub": "x", "email": "x@example.com", "email_verified": false, "groups": []string{"hyve-users"}}
	assert.Empty(t, oidcSessionCookie(signInWith(t, ts, idp, "good-code")))

	idp.claims = map[string]any{"sub": "x", "email": "x@example.com", "groups": []string{"other"}}
	resp = signInWith(t, ts, idp, "good-code")
	assert.Empty(t, oidcSessionCookie(resp))
	assert.Contains(t, resp.Header.Get("Location"), "group")

	idp.claims = map[string]any{"sub": "x", "email": "x@example.com", "email_verified": true, "groups": []string{"hyve-users"}}
	assert.NotEmpty(t, oidcSessionCookie(signInWith(t, ts, idp, "good-code")))
}

func TestOIDCRedirectStaysOnHost(t *testing.T) {
	assert.Equal(t, "/clusters?x=1", safeRedirect("/clusters?x=1"))
	for _, r := range []string{"https://evil.example", "//evil.example", "/\\evil.example", "clusters", ""} {
		assert.Equal(t, "/", safeRedirect(r), r)
	}
}

func TestAuthMethodsAndNoPasswords(t *testing.T) {
	ts, store, _ := newOIDCHost(t, OIDCConfig{DisplayName: "Keycloak"})
	resp, err := ts.Client().Get(ts.URL + "/v1-public/auth-methods")
	require.NoError(t, err)
	var m AuthMethods
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&m))
	assert.True(t, m.Passwords)
	require.NotNil(t, m.OIDC)
	assert.Equal(t, "Keycloak", m.OIDC.DisplayName)

	addUser(t, store, "bob", "a-password-long-enough")
	srv := NewServer(store, nil, "test")
	srv.NoPasswords = true
	srv.OIDC = &OIDC{Config: OIDCConfig{}, Store: store}
	h := srv.Handler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1-public/login", strings.NewReader(`{"username":"bob","password":"a-password-long-enough"}`)))
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func TestCLISessionOnlyFromTheUI(t *testing.T) {
	store, _ := newStore(t, nil)
	addUser(t, store, "carol", "a-password-long-enough")
	token, _, err := store.Login(context.Background(), "carol", "a-password-long-enough", "")
	require.NoError(t, err)
	h := NewServer(store, nil, "test").Handler()

	// The page: cookie plus the UI header.
	req := httptest.NewRequest(http.MethodPost, "/v1/cli-sessions", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: token})
	req.Header.Set(UIHeader, "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var out UISessionResponse
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&out))
	assert.NotEqual(t, token, out.Token)
	_, err = store.Lookup(context.Background(), out.Token)
	assert.NoError(t, err)

	// A cross-site page can't add the header.
	req = httptest.NewRequest(http.MethodPost, "/v1/cli-sessions", nil)
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: token})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

func hasPassword(t *testing.T, store *Store, name string) bool {
	t.Helper()
	var sec corev1.Secret
	err := store.Client.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: passwordSecretName(name)}, &sec)
	return err == nil
}

// A password user signing in through the provider with their address
// becomes that provider identity's user: same name, no second User, and
// no password from then on.
func TestOIDCLinksThePasswordUserWithTheEmail(t *testing.T) {
	ts, store, idp := newOIDCHost(t, OIDCConfig{})
	ctx := context.Background()
	addUser(t, store, "cedric", "a-password-long-enough", "ops")
	setEmail(t, store, "cedric", "Cedric@Example.com")
	old, _, err := store.Login(ctx, "cedric", "a-password-long-enough", "")
	require.NoError(t, err)

	idp.claims = map[string]any{"sub": "cf-1", "preferred_username": "cbridges", "email": "cedric@example.com", "name": "Cedric B"}
	ident, err := store.Lookup(ctx, oidcSessionCookie(signInWith(t, ts, idp, "good-code")))
	require.NoError(t, err)
	assert.Equal(t, "cedric", ident.Username)

	var users hyvev1alpha1.UserList
	require.NoError(t, store.Client.List(ctx, &users))
	assert.Len(t, users.Items, 1, "no second User")
	u := users.Items[0]
	assert.Equal(t, ProviderOIDC, u.Spec.Provider)
	assert.Equal(t, "cf-1", u.Spec.Subject)
	assert.Equal(t, []string{"ops"}, u.Spec.Groups, "its groups are kept")
	assert.Equal(t, "Cedric B", u.Spec.DisplayName)

	// The password is gone, and so is the session it started.
	assert.False(t, hasPassword(t, store, "cedric"))
	_, err = store.Lookup(ctx, old)
	assert.Error(t, err)
	_, _, err = store.Login(ctx, "cedric", "a-password-long-enough", "")
	assert.ErrorIs(t, err, ErrInvalidCredentials)

	// The next sign-in finds it by its subject.
	ident, err = store.Lookup(ctx, oidcSessionCookie(signInWith(t, ts, idp, "good-code")))
	require.NoError(t, err)
	assert.Equal(t, "cedric", ident.Username)
}

// When hyve can't tell the provider's user is the one with the address,
// the sign-in is refused, not given a second User with it.
func TestOIDCRefusesAnEmailItCantLink(t *testing.T) {
	for name, tc := range map[string]struct {
		setup  func(t *testing.T, store *Store)
		claims map[string]any
	}{
		"unverified": {
			setup: func(t *testing.T, store *Store) {
				addUser(t, store, "dana", "a-password-long-enough")
				setEmail(t, store, "dana", "dana@example.com")
			},
			claims: map[string]any{"email_verified": false},
		},
		"two users have it": {
			setup: func(t *testing.T, store *Store) {
				addUser(t, store, "dana", "a-password-long-enough")
				setEmail(t, store, "dana", "dana@example.com")
				addUser(t, store, "dana-ops", "a-password-long-enough")
				setEmail(t, store, "dana-ops", "DANA@example.com")
			},
		},
		"a service user has it": {
			setup: func(t *testing.T, store *Store) {
				require.NoError(t, store.Client.Create(context.Background(), &hyvev1alpha1.User{
					ObjectMeta: metav1.ObjectMeta{Name: "ci", Annotations: map[string]string{serviceAnnotation: "true"}},
					Spec:       hyvev1alpha1.UserSpec{Email: "dana@example.com"},
				}))
			},
		},
		"another identity has it": {
			setup: func(t *testing.T, store *Store) {
				require.NoError(t, store.Client.Create(context.Background(), &hyvev1alpha1.User{
					ObjectMeta: metav1.ObjectMeta{Name: "dana"},
					Spec:       hyvev1alpha1.UserSpec{Provider: ProviderOIDC, Subject: "someone-else", Email: "dana@example.com"},
				}))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ts, store, idp := newOIDCHost(t, OIDCConfig{})
			tc.setup(t, store)
			var before hyvev1alpha1.UserList
			require.NoError(t, store.Client.List(context.Background(), &before))

			idp.claims = map[string]any{"sub": "d-1", "email": "dana@example.com"}
			for k, v := range tc.claims {
				idp.claims[k] = v
			}
			resp := signInWith(t, ts, idp, "good-code")
			assert.Empty(t, oidcSessionCookie(resp))
			assert.Contains(t, resp.Header.Get("Location"), "/login?")

			var after hyvev1alpha1.UserList
			require.NoError(t, store.Client.List(context.Background(), &after))
			assert.Len(t, after.Items, len(before.Items), "no User made")
			for _, u := range after.Items {
				if u.Spec.Provider == "" && u.Annotations[serviceAnnotation] != "true" {
					assert.True(t, hasPassword(t, store, u.Name), "%s keeps its password", u.Name)
				}
			}
		})
	}
}

// A user from the provider can't be given a password: it would sign in
// around the provider.
func TestNoPasswordForSingleSignOnUsers(t *testing.T) {
	ts, store, idp, srv := newOIDCServer(t, OIDCConfig{}, func(*authorizationv1.SubjectAccessReview) bool { return true })
	addUser(t, store, "root", "a-password-long-enough")
	token, _, err := store.Login(context.Background(), "root", "a-password-long-enough", "")
	require.NoError(t, err)
	idp.claims = map[string]any{"sub": "e-1", "preferred_username": "erin", "email": "erin@example.com"}
	require.NotEmpty(t, oidcSessionCookie(signInWith(t, ts, idp, "good-code")))

	rec := uiRequest(t, srv.Handler(), http.MethodPut, "/v1/users/erin/password", token, SetPasswordRequest{NewPassword: "another-password-long-enough"}, false)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.False(t, hasPassword(t, store, "erin"))
}

// Passwords can be turned off on the Settings page, only by someone who
// signed in through the provider; turned off, password sign-in is refused.
func TestSigninSettingsTurnPasswordsOff(t *testing.T) {
	ts, store, idp, srv := newOIDCServer(t, OIDCConfig{DisplayName: "Cloudflare"}, func(*authorizationv1.SubjectAccessReview) bool { return true })
	h := srv.Handler()
	addUser(t, store, "root", "a-password-long-enough")
	pwToken, _, err := store.Login(context.Background(), "root", "a-password-long-enough", "")
	require.NoError(t, err)

	rec := uiRequest(t, h, http.MethodGet, "/v1/settings/signin", pwToken, nil, false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got SigninSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Equal(t, SigninSettings{Passwords: true, Install: true, SingleSignOn: "Cloudflare"}, got)

	// A password user can't: they haven't shown the provider works.
	rec = uiRequest(t, h, http.MethodPut, "/v1/settings/signin", pwToken, map[string]bool{"passwords": false}, false)
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	idp.claims = map[string]any{"sub": "f-1", "preferred_username": "fay", "email": "fay@example.com"}
	ssoToken := oidcSessionCookie(signInWith(t, ts, idp, "good-code"))
	require.NotEmpty(t, ssoToken)
	rec = uiRequest(t, h, http.MethodPut, "/v1/settings/signin", ssoToken, map[string]bool{"passwords": false}, false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = uiRequest(t, h, http.MethodPost, "/v1-public/login", "", map[string]string{"username": "root", "password": "a-password-long-enough"}, false)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	var m AuthMethods
	rec = uiRequest(t, h, http.MethodGet, "/v1-public/auth-methods", "", nil, false)
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&m))
	assert.False(t, m.Passwords)

	// Without single sign-on the setting doesn't count, so nobody is
	// locked out of a host whose provider was removed.
	srv.OIDC = nil
	assert.False(t, srv.passwordsOff(context.Background()))
	srv.OIDC = &OIDC{Config: OIDCConfig{}, Store: store}

	rec = uiRequest(t, h, http.MethodPut, "/v1/settings/signin", ssoToken, map[string]bool{"passwords": true}, false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = uiRequest(t, h, http.MethodPost, "/v1-public/login", "", map[string]string{"username": "root", "password": "a-password-long-enough"}, false)
	assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	// Turned off by the install, the page's setting still wins, until
	// it's reset to the install's.
	srv.NoPasswords = true
	assert.False(t, srv.passwordsOff(context.Background()))
	rec = uiRequest(t, h, http.MethodPut, "/v1/settings/signin", ssoToken, map[string]bool{"reset": true}, false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Equal(t, SigninSettings{Passwords: false, Install: false, Overridden: false, SingleSignOn: "single sign-on"}, got)
	assert.True(t, srv.passwordsOff(context.Background()))
}
