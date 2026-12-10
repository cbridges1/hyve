package signin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const ssoPath = "/v1/settings/sso"

// newSSOHost is a host whose install sets no provider up, with a password
// user, root, signed in.
func newSSOHost(t *testing.T) (ts *httptest.Server, store *Store, srv *Server, rootToken string) {
	t.Helper()
	store, _ = newStore(t, func(*authorizationv1.SubjectAccessReview) bool { return true })
	srv = NewServer(store, nil, "test")
	ts = httptest.NewServer(nil)
	t.Cleanup(ts.Close)
	srv.PublicURL = ts.URL
	ts.Config.Handler = srv.Handler()
	addUser(t, store, "root", "a-password-long-enough")
	rootToken, _, err := store.Login(context.Background(), "root", "a-password-long-enough", "")
	require.NoError(t, err)
	return ts, store, srv, rootToken
}

func putSSO(t *testing.T, srv *Server, token string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	return uiRequest(t, srv.Handler(), http.MethodPut, ssoPath, token, body, false)
}

func ssoBody(idp *fakeIdP, more map[string]any) map[string]any {
	b := map[string]any{"enabled": true, "issuer": idp.URL, "clientID": "hyve", "clientSecret": "s3cret", "displayName": "Keycloak"}
	for k, v := range more {
		if v == nil {
			delete(b, k)
		} else {
			b[k] = v
		}
	}
	return b
}

func authMethodsOf(t *testing.T, srv *Server) AuthMethods {
	t.Helper()
	var m AuthMethods
	rec := uiRequest(t, srv.Handler(), http.MethodGet, "/v1-public/auth-methods", "", nil, false)
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&m))
	return m
}

// A provider saved on the Settings page signs people in at once, and stops
// when it's turned off, without a restart.
func TestSSOSettingsOnAndOff(t *testing.T) {
	ts, store, srv, root := newSSOHost(t)
	idp := newFakeIdP(t)
	assert.Nil(t, authMethodsOf(t, srv).OIDC)

	rec := putSSO(t, srv, root, ssoBody(idp, nil))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "s3cret")
	require.NotNil(t, authMethodsOf(t, srv).OIDC)
	assert.Equal(t, "Keycloak", authMethodsOf(t, srv).OIDC.DisplayName)

	idp.claims = map[string]any{"sub": "g-1", "preferred_username": "gus", "email": "gus@example.com"}
	ident, err := store.Lookup(context.Background(), oidcSessionCookie(signInWith(t, ts, idp, "good-code")))
	require.NoError(t, err)
	assert.Equal(t, "gus", ident.Username)
	assert.Same(t, srv.oidc(context.Background()), srv.oidc(context.Background()), "the provider is kept between sign-ins")

	var got SSOSettings
	rec = uiRequest(t, srv.Handler(), http.MethodGet, ssoPath, root, nil, false)
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.NotContains(t, rec.Body.String(), "s3cret")
	assert.True(t, got.Enabled && got.ClientSecretSet && !got.Fixed)
	assert.Equal(t, ts.URL+"/v1-public/oidc/callback", got.RedirectURL)
	assert.Equal(t, "groups", got.GroupsClaim)

	rec = putSSO(t, srv, root, ssoBody(idp, map[string]any{"enabled": false, "clientSecret": nil}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Nil(t, authMethodsOf(t, srv).OIDC)
	v, err := store.savedSSO(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "s3cret", v.ClientSecret, "left out, the secret is kept")
	resp, err := ts.Client().Get(ts.URL + "/v1-public/oidc/start")
	require.NoError(t, err)
	assert.Contains(t, resp.Header.Get("Location"), "/login?error=")
}

func TestSSOSettingsRefused(t *testing.T) {
	_, store, srv, root := newSSOHost(t)
	idp := newFakeIdP(t)
	for name, more := range map[string]map[string]any{
		"no client ID":       {"clientID": ""},
		"no secret":          {"clientSecret": nil},
		"not a URL":          {"issuer": "id.example.com"},
		"plain http":         {"issuer": "http://id.example.com"},
		"no provider there":  {"issuer": idp.URL + "/nowhere"},
		"a scope with space": {"scopes": []string{"profile email"}},
	} {
		rec := putSSO(t, srv, root, ssoBody(idp, more))
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, name+": "+rec.Body.String())
	}
	var sec corev1.Secret
	assert.Error(t, store.Client.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: SSOSecret}, &sec), "nothing is saved")

	// The saved secret never goes to another issuer.
	require.Equal(t, http.StatusOK, putSSO(t, srv, root, ssoBody(idp, nil)).Code)
	other := newFakeIdP(t)
	rec := putSSO(t, srv, root, ssoBody(other, map[string]any{"clientSecret": nil}))
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)

	// Without its own address, the host can't be called back.
	srv.PublicURL = ""
	assert.Equal(t, http.StatusUnprocessableEntity, putSSO(t, srv, root, ssoBody(idp, nil)).Code)
}

func TestSSOSettingsNeedAccess(t *testing.T) {
	store, _ := newStore(t, func(sar *authorizationv1.SubjectAccessReview) bool {
		ra := sar.Spec.ResourceAttributes
		return ra.Name == SSOSecret && ra.Resource == "secrets" && ra.Namespace == ns && ra.Verb == "get"
	})
	srv := NewServer(store, nil, "test")
	addUser(t, store, "vic", "a-password-long-enough")
	token, _, err := store.Login(context.Background(), "vic", "a-password-long-enough", "")
	require.NoError(t, err)
	assert.Equal(t, http.StatusUnauthorized, uiRequest(t, srv.Handler(), http.MethodGet, ssoPath, "", nil, false).Code)
	assert.Equal(t, http.StatusOK, uiRequest(t, srv.Handler(), http.MethodGet, ssoPath, token, nil, false).Code)
	assert.Equal(t, http.StatusForbidden, putSSO(t, srv, token, map[string]any{}).Code)
}

// Nobody changes the provider they depend on: it takes a password, and
// password sign-in being on.
func TestSSOSettingsDontLockOut(t *testing.T) {
	ts, store, srv, root := newSSOHost(t)
	idp := newFakeIdP(t)
	ctx := context.Background()

	// "Single sign-on only" left from before doesn't come with a provider
	// nobody has signed in through.
	require.NoError(t, store.setPasswordsTurnedOff(ctx, true))
	require.Equal(t, http.StatusOK, putSSO(t, srv, root, ssoBody(idp, nil)).Code)
	assert.True(t, authMethodsOf(t, srv).Passwords)

	idp.claims = map[string]any{"sub": "h-1", "preferred_username": "hal", "email": "hal@example.com"}
	hal := oidcSessionCookie(signInWith(t, ts, idp, "good-code"))
	require.NotEmpty(t, hal)
	assert.Equal(t, http.StatusConflict, putSSO(t, srv, hal, ssoBody(idp, map[string]any{"enabled": false})).Code)

	require.NoError(t, store.setPasswordsTurnedOff(ctx, true))
	assert.Equal(t, http.StatusConflict, putSSO(t, srv, root, ssoBody(idp, map[string]any{"enabled": false})).Code)
	require.NoError(t, store.setPasswordsTurnedOff(ctx, false))
	assert.Equal(t, http.StatusOK, putSSO(t, srv, root, ssoBody(idp, map[string]any{"enabled": false})).Code)
}

// The install's provider wins, and the page can't change it.
func TestSSOSettingsFixedByTheInstall(t *testing.T) {
	_, store, idp, srv := newOIDCServer(t, OIDCConfig{DisplayName: "Cloudflare", ClientSecret: "installs"}, func(*authorizationv1.SubjectAccessReview) bool { return true })
	require.NoError(t, store.Client.Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: SSOSecret},
		Data:       map[string][]byte{"enabled": []byte("true"), "config": []byte(`{"issuer":"https://other.example","clientID":"x"}`)},
	}))
	addUser(t, store, "root", "a-password-long-enough")
	root, _, err := store.Login(context.Background(), "root", "a-password-long-enough", "")
	require.NoError(t, err)

	rec := uiRequest(t, srv.Handler(), http.MethodGet, ssoPath, root, nil, false)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), "installs")
	var got SSOSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.True(t, got.Fixed && got.Enabled && got.ClientSecretSet)
	assert.Equal(t, idp.URL, got.Issuer)
	assert.Equal(t, "Cloudflare", authMethodsOf(t, srv).OIDC.DisplayName)
	assert.Equal(t, http.StatusConflict, putSSO(t, srv, root, ssoBody(idp, nil)).Code)
}
