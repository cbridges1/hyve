package signin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// SSOSecret holds the identity provider the Settings page configures, in
// the host's namespace, client secret included. Who may read or change it
// is who may get or update it (admins). It's ignored while the install
// configures a provider (the chart's auth.oidc).
const SSOSecret = "hyve-sso"

const (
	keySSOEnabled      = "enabled"      // "true" when it's turned on
	keySSOClientSecret = "clientSecret" // the provider's client secret
	keySSOConfig       = "config"       // the rest: ssoConfig, as JSON

	// ssoCheckTimeout bounds fetching a provider's discovery document.
	ssoCheckTimeout = 10 * time.Second
)

// ssoConfig is what the Settings page edits, apart from the client secret
// and whether it's on.
type ssoConfig struct {
	Issuer         string   `json:"issuer"`
	ClientID       string   `json:"clientID"`
	DisplayName    string   `json:"displayName"`
	Scopes         []string `json:"scopes"`
	GroupsClaim    string   `json:"groupsClaim"`
	UsernameClaim  string   `json:"usernameClaim"`
	AllowedDomains []string `json:"allowedDomains"`
	AllowedGroups  []string `json:"allowedGroups"`
}

// savedSSO is the SSOSecret Secret's content.
type savedSSO struct {
	ssoConfig
	Enabled      bool
	ClientSecret string
}

// tidy trims what was typed and fills in the defaults.
func (c *ssoConfig) tidy() {
	for _, f := range []*string{&c.Issuer, &c.ClientID, &c.DisplayName, &c.GroupsClaim, &c.UsernameClaim} {
		*f = strings.TrimSpace(*f)
	}
	for _, l := range []*[]string{&c.Scopes, &c.AllowedDomains, &c.AllowedGroups} {
		out := []string{}
		for _, v := range *l {
			if v = strings.TrimSpace(v); v != "" {
				out = append(out, v)
			}
		}
		*l = out
	}
	if c.GroupsClaim == "" {
		c.GroupsClaim = "groups"
	}
	if c.UsernameClaim == "" {
		c.UsernameClaim = "preferred_username"
	}
}

func (s *Store) savedSSO(ctx context.Context) (savedSSO, error) {
	var v savedSSO
	var sec corev1.Secret
	err := s.Client.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: SSOSecret}, &sec)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return v, err
	default:
		if b := sec.Data[keySSOConfig]; len(b) > 0 {
			if err := json.Unmarshal(b, &v.ssoConfig); err != nil {
				return v, fmt.Errorf("the %s Secret's %s: %w", SSOSecret, keySSOConfig, err)
			}
		}
		v.Enabled = string(sec.Data[keySSOEnabled]) == "true"
		v.ClientSecret = string(sec.Data[keySSOClientSecret])
	}
	v.tidy()
	return v, nil
}

func (s *Store) saveSSO(ctx context.Context, v savedSSO) error {
	cfg, err := json.Marshal(v.ssoConfig)
	if err != nil {
		return err
	}
	data := map[string][]byte{
		keySSOEnabled:      []byte(fmt.Sprint(v.Enabled)),
		keySSOClientSecret: []byte(v.ClientSecret),
		keySSOConfig:       cfg,
	}
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: SSOSecret}}
	err = s.Client.Get(ctx, client.ObjectKeyFromObject(sec), sec)
	if apierrors.IsNotFound(err) {
		sec.Type = corev1.SecretTypeOpaque
		sec.Data = data
		return s.Client.Create(ctx, sec)
	}
	if err != nil {
		return err
	}
	sec.Data = data
	return s.Client.Update(ctx, sec)
}

// ssoCache keeps the OIDC made from the saved settings, so the provider's
// discovery document isn't fetched for every sign-in.
type ssoCache struct {
	mu   sync.Mutex
	oidc *OIDC
}

// oidc is the identity provider users sign in through, or nil: the
// install's, else the one saved on the Settings page while it's turned on.
// The Secret is read each time, so a change counts at once, on every
// replica. If it can't be read, the provider stays what it last was.
func (s *Server) oidc(ctx context.Context) *OIDC {
	if s.OIDC != nil {
		return s.OIDC
	}
	v, err := s.Store.savedSSO(ctx)
	s.sso.mu.Lock()
	defer s.sso.mu.Unlock()
	if err != nil {
		log.Printf("signin: reading the single sign-on settings: %v", err)
		return s.sso.oidc
	}
	if !v.Enabled || v.Issuer == "" || v.ClientID == "" || s.publicURL() == "" {
		s.sso.oidc = nil
		return nil
	}
	cfg := OIDCConfig{
		Issuer: v.Issuer, ClientID: v.ClientID, ClientSecret: v.ClientSecret,
		PublicURL: s.publicURL(), DisplayName: v.DisplayName, Scopes: v.Scopes,
		GroupsClaim: v.GroupsClaim, UsernameClaim: v.UsernameClaim,
		AllowedDomains: v.AllowedDomains, AllowedGroups: v.AllowedGroups,
	}
	if s.sso.oidc == nil || !reflect.DeepEqual(s.sso.oidc.Config, cfg) {
		s.sso.oidc = &OIDC{Config: cfg, Store: s.Store}
	}
	return s.sso.oidc
}

// SSOSettings is GET /v1/settings/sso. The client secret is never sent
// back: ClientSecretSet says whether there is one.
type SSOSettings struct {
	ssoConfig
	Enabled         bool `json:"enabled"`
	ClientSecretSet bool `json:"clientSecretSet"`
	// Fixed says the install configures the provider (auth.oidc), so the
	// Settings page can only show it.
	Fixed bool `json:"fixed"`
	// RedirectURL is what to register with the provider; empty when the
	// host doesn't know its own address, and then it can't be turned on.
	RedirectURL string `json:"redirectURL"`
}

// SSOSettingsUpdate is PUT /v1/settings/sso: the settings as they should
// be, whole, except that a ClientSecret left out keeps the saved one.
type SSOSettingsUpdate struct {
	ssoConfig
	Enabled      bool    `json:"enabled"`
	ClientSecret *string `json:"clientSecret,omitempty"`
}

func (s *Server) ssoView(v savedSSO) SSOSettings {
	out := SSOSettings{ssoConfig: v.ssoConfig, Enabled: v.Enabled, ClientSecretSet: v.ClientSecret != ""}
	if s.publicURL() != "" {
		out.RedirectURL = (&OIDC{Config: OIDCConfig{PublicURL: s.publicURL()}}).callbackURL()
	}
	if s.OIDC != nil {
		c := s.OIDC.Config
		out.ssoConfig = ssoConfig{
			Issuer: c.Issuer, ClientID: c.ClientID, DisplayName: c.DisplayName, Scopes: c.Scopes,
			GroupsClaim: c.GroupsClaim, UsernameClaim: c.UsernameClaim,
			AllowedDomains: c.AllowedDomains, AllowedGroups: c.AllowedGroups,
		}
		out.tidy()
		out.Enabled, out.ClientSecretSet, out.Fixed = true, c.ClientSecret != "", true
		out.RedirectURL = s.OIDC.callbackURL()
	}
	return out
}

// maySSOSettings checks, as the caller, verb on the SSOSecret Secret,
// writing the error response when the answer is no.
func (s *Server) maySSOSettings(w http.ResponseWriter, r *http.Request, verb string) (Identity, bool) {
	ident, ok := s.authenticate(w, r)
	if !ok {
		return Identity{}, false
	}
	sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User:   ident.KubeUser(),
		Groups: ident.KubeGroups(),
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: s.Store.Namespace, Resource: "secrets", Name: SSOSecret, Verb: verb, Version: "v1",
		},
	}}
	if err := s.Store.Client.Create(r.Context(), sar); err != nil {
		log.Printf("signin: access review for %s on the single sign-on settings: %v", ident.Username, err)
		writeError(w, http.StatusInternalServerError, "ServerError", "couldn't check permissions")
		return Identity{}, false
	}
	if !sar.Status.Allowed {
		writeError(w, http.StatusForbidden, "Forbidden", "you can't "+verb+" the single sign-on settings")
		return Identity{}, false
	}
	return ident, true
}

func (s *Server) handleGetSSOSettings(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.maySSOSettings(w, r, "get"); !ok {
		return
	}
	v, err := s.Store.savedSSO(r.Context())
	if err != nil && s.OIDC == nil {
		log.Printf("signin: reading the single sign-on settings: %v", err)
		writeError(w, http.StatusInternalServerError, "ServerError", "couldn't read the single sign-on settings")
		return
	}
	writeJSON(w, http.StatusOK, s.ssoView(v))
}

// handleUpdateSSOSettings saves the identity provider. Turning it on takes
// a provider that answers. Changing one that's on takes passwords being on
// and a caller who has one, so a mistake in it leaves them a way back in.
func (s *Server) handleUpdateSSOSettings(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.maySSOSettings(w, r, "update")
	if !ok {
		return
	}
	var req SSOSettingsUpdate
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "InvalidBodyContent", "the request body isn't valid JSON")
		return
	}
	if s.OIDC != nil {
		writeError(w, http.StatusConflict, "Fixed", "single sign-on is set by the install (auth.oidc); change it there")
		return
	}
	ctx := r.Context()
	cur, err := s.Store.savedSSO(ctx)
	if err != nil {
		log.Printf("signin: reading the single sign-on settings: %v", err)
		writeError(w, http.StatusInternalServerError, "ServerError", "couldn't read the single sign-on settings")
		return
	}
	if cur.Enabled {
		off, err := s.passwordsTurnedOff(ctx)
		if err == nil && !off {
			off, err = s.lacksPassword(ctx, ident.Username)
			if err == nil && off {
				writeError(w, http.StatusConflict, "NoPassword",
					"you have no password, so a mistake here could lock you out; sign in as an admin with a password to change single sign-on")
				return
			}
		}
		if err != nil {
			log.Printf("signin: checking how %s signs in: %v", ident.Username, err)
			writeError(w, http.StatusInternalServerError, "ServerError", "couldn't read the sign-in settings")
			return
		}
		if off {
			writeError(w, http.StatusConflict, "SingleSignOnOnly",
				"single sign-on is the only way in; turn password sign-in on before changing it")
			return
		}
	}

	next := savedSSO{ssoConfig: req.ssoConfig, Enabled: req.Enabled, ClientSecret: cur.ClientSecret}
	next.tidy()
	switch {
	case req.ClientSecret != nil:
		next.ClientSecret = *req.ClientSecret
	case next.Issuer == "":
		next.ClientSecret = ""
	case cur.ClientSecret != "" && next.Issuer != cur.Issuer:
		// The saved secret is the old provider's: never send it to another.
		writeError(w, http.StatusUnprocessableEntity, "InvalidFormat", "the issuer changed: enter its client secret too")
		return
	}
	if err := s.checkSSO(ctx, next); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "InvalidFormat", err.Error())
		return
	}
	if next.Enabled && !cur.Enabled {
		// "Single sign-on only" may be left from an earlier provider. This
		// one hasn't signed anyone in yet.
		if err := s.Store.setPasswordsTurnedOff(ctx, false); err != nil {
			log.Printf("signin: saving the sign-in settings: %v", err)
			writeError(w, http.StatusInternalServerError, "ServerError", "couldn't save the sign-in settings")
			return
		}
	}
	if err := s.Store.saveSSO(ctx, next); err != nil {
		log.Printf("signin: saving the single sign-on settings: %v", err)
		writeError(w, http.StatusInternalServerError, "ServerError", "couldn't save the single sign-on settings")
		return
	}
	log.Printf("signin: %s saved the single sign-on settings (issuer %q, enabled %v)", ident.Username, next.Issuer, next.Enabled)
	writeJSON(w, http.StatusOK, s.ssoView(next))
}

// lacksPassword says whether username has no password to sign in with.
func (s *Server) lacksPassword(ctx context.Context, username string) (bool, error) {
	var sec corev1.Secret
	err := s.Store.Client.Get(ctx, client.ObjectKey{Namespace: s.Store.Namespace, Name: passwordSecretName(username)}, &sec)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	return false, err
}

// checkSSO says what's wrong with the settings. Turned off they may be
// incomplete; turned on, the provider has to answer.
func (s *Server) checkSSO(ctx context.Context, v savedSSO) error {
	if v.Issuer != "" {
		u, err := url.Parse(v.Issuer)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
			return errors.New("the issuer must be a URL, such as https://id.example.com")
		}
		// The client secret goes there.
		if ip := net.ParseIP(u.Hostname()); u.Scheme == "http" && u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return errors.New("the issuer must be an https URL")
		}
	}
	for _, sc := range v.Scopes {
		if strings.ContainsAny(sc, " \t\r\n") {
			return fmt.Errorf("%q isn't a scope: separate scopes with commas", sc)
		}
	}
	if !v.Enabled {
		return nil
	}
	switch {
	case s.publicURL() == "":
		return errors.New("the host doesn't know its own address: install hyve with --host-url first")
	case v.Issuer == "":
		return errors.New("the issuer is required")
	case v.ClientID == "":
		return errors.New("the client ID is required")
	case v.ClientSecret == "":
		return errors.New("the client secret is required")
	}
	ctx, cancel := context.WithTimeout(ctx, ssoCheckTimeout)
	defer cancel()
	if _, err := oidc.NewProvider(ctx, v.Issuer); err != nil {
		log.Printf("signin: checking the identity provider at %s: %v", v.Issuer, err)
		msg := []rune(err.Error())
		if len(msg) > 200 {
			msg = append(msg[:200], '…')
		}
		return fmt.Errorf("couldn't reach an identity provider at %s: %s", v.Issuer, string(msg))
	}
	return nil
}
