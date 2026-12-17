package signin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cbridges1/hyve/internal/settings"
)

func hostSetting(t *testing.T, v HostSettings, k settings.Key) HostSetting {
	t.Helper()
	for _, s := range v.Settings {
		if s.Key == k {
			return s
		}
	}
	t.Fatalf("no %s", k)
	return HostSetting{}
}

// The install's values are defaults: the page overrides one until it's
// reset, and sessions follow at once.
func TestHostSettings(t *testing.T) {
	install := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "hyve-system", Name: settings.InstallConfigMap},
		Data:       map[string]string{"sessionTTL": "16h", "sessionMaxAge": "720h", "auditLog": "true", "fleetCopyDownstream": "true"},
	}
	allow := func(sar *authorizationv1.SubjectAccessReview) bool { return sar.Spec.User == "hyve:root" }
	s, _ := newStore(t, allow, install)
	live := &settings.Live{Reader: s.Client, Namespace: "hyve-system", Fallback: settings.Values{settings.ShellImage: "shell:1"}}
	s.Settings = live
	srv := NewServer(s, nil, "test")
	srv.Settings = live
	h := srv.Handler()
	addUser(t, s, "root", "a-password-long-enough")
	addUser(t, s, "bob", "a-password-long-enough")
	root, _, err := s.Login(context.Background(), "root", "a-password-long-enough", "")
	require.NoError(t, err)
	bob, _, err := s.Login(context.Background(), "bob", "a-password-long-enough", "")
	require.NoError(t, err)

	rec := uiRequest(t, h, http.MethodGet, "/v1/settings/host", bob, nil, false)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	rec = uiRequest(t, h, http.MethodGet, "/v1/settings/host", root, nil, false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var got HostSettings
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Equal(t, HostSetting{Key: settings.SessionTTL, Kind: settings.KindDuration, Value: "16h", Install: "16h", Source: settings.FromInstall}, hostSetting(t, got, settings.SessionTTL))
	assert.Equal(t, settings.FromDefault, hostSetting(t, got, settings.ShellImage).Source)
	assert.Equal(t, "shell:1", hostSetting(t, got, settings.ShellImage).Value)
	assert.Equal(t, 16*time.Hour, s.ttl())

	rec = uiRequest(t, h, http.MethodPut, "/v1/settings/host", root, HostSettingsUpdate{Set: map[settings.Key]string{settings.SessionTTL: "96h", settings.ShellImage: ""}}, false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&got))
	assert.Equal(t, HostSetting{Key: settings.SessionTTL, Kind: settings.KindDuration, Value: "96h", Install: "16h", Source: settings.FromOverride}, hostSetting(t, got, settings.SessionTTL))
	assert.Equal(t, 96*time.Hour, s.ttl())
	assert.Equal(t, "", live.Current().String(settings.ShellImage), "the shell is off")

	// Re-running the install changes what wasn't overridden only.
	install.Data["sessionTTL"], install.Data["auditLog"] = "8h", "false"
	require.NoError(t, s.Client.Update(context.Background(), install))
	live.Forget()
	assert.Equal(t, 96*time.Hour, s.ttl())
	assert.False(t, live.Current().Bool(settings.AuditLog))

	for name, body := range map[string]HostSettingsUpdate{
		"longer than the longest": {Set: map[settings.Key]string{settings.SessionTTL: "800h"}},
		"not a duration":          {Set: map[settings.Key]string{settings.SessionMaxAge: "4 days"}},
		"too short":               {Set: map[settings.Key]string{settings.SessionTTL: "1m"}},
		"not a setting":           {Set: map[settings.Key]string{"listen": ":80"}},
		"not a proxy":             {Set: map[settings.Key]string{settings.TrustedProxies: "10.0.0.0/8, nowhere"}},
		"set and reset":           {Set: map[settings.Key]string{settings.AuditLog: "true"}, Reset: []settings.Key{settings.AuditLog}},
		"empty agent image":       {Set: map[settings.Key]string{settings.AgentImage: ""}},
	} {
		rec = uiRequest(t, h, http.MethodPut, "/v1/settings/host", root, body, false)
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, name)
	}
	rec = uiRequest(t, h, http.MethodPut, "/v1/settings/host", bob, HostSettingsUpdate{Set: map[settings.Key]string{settings.SessionTTL: "1h"}}, false)
	assert.Equal(t, http.StatusForbidden, rec.Code)

	// A public URL has to answer as a hyve host.
	nothere := httptest.NewServer(http.NotFoundHandler())
	defer nothere.Close()
	rec = uiRequest(t, h, http.MethodPut, "/v1/settings/host", root, HostSettingsUpdate{Set: map[settings.Key]string{settings.PublicURL: nothere.URL}}, false)
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"kind":"hyve-host","version":"test"}`))
	}))
	defer host.Close()
	rec = uiRequest(t, h, http.MethodPut, "/v1/settings/host", root, HostSettingsUpdate{Set: map[settings.Key]string{settings.PublicURL: host.URL + "/", settings.TrustedProxies: "10.0.0.0/8, 192.0.2.1"}}, false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, host.URL, srv.publicURL())
	assert.True(t, srv.trusted("192.0.2.1"))
	assert.True(t, srv.trusted("10.1.2.3"))

	rec = uiRequest(t, h, http.MethodPut, "/v1/settings/host", root, HostSettingsUpdate{Reset: []settings.Key{settings.SessionTTL, settings.TrustedProxies}}, false)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, 8*time.Hour, s.ttl())
	assert.False(t, srv.trusted("10.1.2.3"))
}
