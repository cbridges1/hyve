package signin

import (
	"context"
	"encoding/json"
	"log"
	"net/http"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// SigninSecret holds the sign-in settings the Settings page changes, in the
// host's namespace: whether password sign-in is on. A Secret, like the
// email settings, so who may read or change it is who may get or update
// it (admins), and the host needs no more access than it has.
const SigninSecret = "hyve-signin"

// keyPasswords is "false" when password sign-in is turned off.
const keyPasswords = "passwords"

// passwordsOff says whether password sign-in is off: as the Settings page
// set it, else as the install did (NoPasswords, the chart's
// auth.passwords=false). It counts only while single sign-on is
// configured, so a host whose provider was removed can be signed in to
// again. A failure to read the page's setting leaves the install's.
func (s *Server) passwordsOff(ctx context.Context) bool {
	if s.oidc(ctx) == nil {
		return false
	}
	off, err := s.passwordsTurnedOff(ctx)
	if err != nil {
		log.Printf("signin: reading the sign-in settings: %v", err)
		return s.NoPasswords
	}
	return off
}

// passwordsTurnedOff is the page's setting, else the install's.
func (s *Server) passwordsTurnedOff(ctx context.Context) (bool, error) {
	off, set, err := s.Store.passwordsSetting(ctx)
	if err != nil || !set {
		return s.NoPasswords, err
	}
	return off, nil
}

// passwordsSetting is the Settings page's setting, and whether there is
// one.
func (s *Store) passwordsSetting(ctx context.Context) (off, set bool, err error) {
	var sec corev1.Secret
	err = s.Client.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: SigninSecret}, &sec)
	if apierrors.IsNotFound(err) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	v, ok := sec.Data[keyPasswords]
	return string(v) == "false", ok, nil
}

// resetPasswordsSetting removes the page's setting, leaving the install's.
func (s *Store) resetPasswordsSetting(ctx context.Context) error {
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: SigninSecret}}
	err := s.Client.Delete(ctx, sec)
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

func (s *Store) setPasswordsTurnedOff(ctx context.Context, off bool) error {
	data := map[string][]byte{keyPasswords: []byte("true")}
	if off {
		data[keyPasswords] = []byte("false")
	}
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: SigninSecret}}
	err := s.Client.Get(ctx, client.ObjectKeyFromObject(sec), sec)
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

// SigninSettings is GET and PUT /v1/settings/signin.
type SigninSettings struct {
	// Passwords says whether users may sign in with a password.
	Passwords bool `json:"passwords"`
	// Install is what the install set (auth.passwords), and Overridden
	// says the Settings page changed it: resetting goes back to Install.
	Install    bool `json:"install"`
	Overridden bool `json:"overridden"`
	// SingleSignOn is the identity provider's name; empty when there's
	// none, and then passwords can't be turned off.
	SingleSignOn string `json:"singleSignOn,omitempty"`
}

func (s *Server) signinSettings(ctx context.Context) SigninSettings {
	v := SigninSettings{Passwords: !s.passwordsOff(ctx), Install: !s.NoPasswords}
	if _, set, err := s.Store.passwordsSetting(ctx); err == nil {
		v.Overridden = set
	}
	if o := s.oidc(ctx); o != nil {
		v.SingleSignOn = o.displayName()
	}
	return v
}

// maySigninSettings checks, as the caller, verb on the SigninSecret
// Secret, writing the error response when the answer is no.
func (s *Server) maySigninSettings(w http.ResponseWriter, r *http.Request, verb string) (Identity, bool) {
	ident, ok := s.authenticate(w, r)
	if !ok {
		return Identity{}, false
	}
	sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User:   ident.KubeUser(),
		Groups: ident.KubeGroups(),
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: s.Store.Namespace, Resource: "secrets", Name: SigninSecret, Verb: verb, Version: "v1",
		},
	}}
	if err := s.Store.Client.Create(r.Context(), sar); err != nil {
		log.Printf("signin: access review for %s on the sign-in settings: %v", ident.Username, err)
		writeError(w, http.StatusInternalServerError, "ServerError", "couldn't check permissions")
		return Identity{}, false
	}
	if !sar.Status.Allowed {
		writeError(w, http.StatusForbidden, "Forbidden", "you can't "+verb+" the sign-in settings")
		return Identity{}, false
	}
	return ident, true
}

func (s *Server) handleGetSigninSettings(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.maySigninSettings(w, r, "get"); !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.signinSettings(r.Context()))
}

// handleUpdateSigninSettings turns password sign-in on or off. Off needs
// single sign-on, and a caller who signed in through it: whoever turns
// passwords off has just shown the provider works, so they aren't locking
// everyone out, themselves included.
func (s *Server) handleUpdateSigninSettings(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.maySigninSettings(w, r, "update")
	if !ok {
		return
	}
	var req struct {
		Passwords *bool `json:"passwords"`
		// Reset goes back to the install's setting.
		Reset bool `json:"reset"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil || (req.Passwords == nil) == !req.Reset {
		writeError(w, http.StatusBadRequest, "InvalidBodyContent", `send {"passwords": true|false} or {"reset": true}`)
		return
	}
	ctx := r.Context()
	if req.Reset {
		on := !s.NoPasswords
		req.Passwords = &on
	}
	if !*req.Passwords {
		o := s.oidc(ctx)
		if o == nil {
			writeError(w, http.StatusConflict, "NoSingleSignOn", "single sign-on isn't configured: with passwords off, nobody could sign in")
			return
		}
		u, err := s.Store.getUser(ctx, ident.Username)
		if err != nil || u.Spec.Provider != ProviderOIDC || ident.Kind != KindSession {
			writeError(w, http.StatusConflict, "NotSingleSignOn",
				"sign in through "+o.displayName()+" before turning passwords off, so you know it works")
			return
		}
	}
	save := func() error { return s.Store.setPasswordsTurnedOff(ctx, !*req.Passwords) }
	if req.Reset {
		save = func() error { return s.Store.resetPasswordsSetting(ctx) }
	}
	if err := save(); err != nil {
		log.Printf("signin: saving the sign-in settings: %v", err)
		writeError(w, http.StatusInternalServerError, "ServerError", "couldn't save the sign-in settings")
		return
	}
	log.Printf("signin: %s turned password sign-in %s%s", ident.Username, map[bool]string{true: "on", false: "off"}[*req.Passwords], map[bool]string{true: " (the install's setting)"}[req.Reset])
	writeJSON(w, http.StatusOK, s.signinSettings(ctx))
}
