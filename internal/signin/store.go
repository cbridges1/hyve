package signin

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyvev1alpha1 "github.com/cbridges1/hyve/internal/apis/hyve/v1alpha1"
	"github.com/cbridges1/hyve/internal/settings"
)

const (
	// UserPrefix and GroupPrefix are what Kubernetes sees: a User "alice"
	// in group "ops" is impersonated as user "hyve:alice", group "hyve:ops".
	UserPrefix  = "hyve:"
	GroupPrefix = "hyve:"

	// MinPasswordLength matches Rancher's default password-min-length.
	MinPasswordLength = 12

	// DefaultSessionTTL matches Rancher's auth-user-session-ttl-minutes.
	// A sign-in's session slides: each use (checked at most every
	// extendEvery) moves its end to SessionTTL after it, so it ends after
	// that long unused, and never later than SessionMaxAge after sign-in.
	DefaultSessionTTL = 16 * time.Hour
	// DefaultSessionMaxAge is the longest a sign-in lasts, used or not.
	DefaultSessionMaxAge = 30 * 24 * time.Hour

	// BootstrapAdmin is the User the host creates on first start.
	BootstrapAdmin = "admin"

	labelPasswordFor = "hyve.io/password-for"
	labelSessionFor  = "hyve.io/session-for"
	keyHash          = "hash"
	keyExpiresAt     = "expiresAt"
	// keyNotAfter on a session: the latest its sliding end can move to.
	keyNotAfter = "notAfter"
	// keyGroups on a session: the identity provider's groups at sign-in,
	// one per line, added to the User's own.
	keyGroups        = "groups"
	keyBootstrap     = "bootstrapPassword"
	identityCacheTTL = 30 * time.Second
	bcryptCost       = 12
)

var (
	// ErrInvalidCredentials covers an unknown user, a wrong password and a
	// disabled user alike, so a caller can't tell which.
	ErrInvalidCredentials = errors.New("invalid username or password")
	// ErrMustChangePassword means the password was right but has to be
	// changed before a session is issued.
	ErrMustChangePassword = errors.New("password must be changed")
	// ErrInvalidSession is any session that's malformed, unknown, expired
	// or belongs to a disabled or deleted user.
	ErrInvalidSession = errors.New("invalid or expired session")
	// ErrInvalidNewPassword means a password change was refused by the
	// password policy.
	ErrInvalidNewPassword = errors.New("invalid new password")

	usernamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
)

// ValidUsername reports whether name can be a User's name. The CRD enforces
// the same rule.
func ValidUsername(name string) bool {
	return len(name) <= 63 && usernamePattern.MatchString(name)
}

// ValidatePassword applies the password policy.
func ValidatePassword(password string) error {
	if len(password) < MinPasswordLength {
		return fmt.Errorf("password must be at least %d characters", MinPasswordLength)
	}
	if len(password) > 72 {
		return errors.New("password must be at most 72 bytes") // bcrypt's limit
	}
	return nil
}

// Identity is a signed-in user as Kubernetes should see it.
type Identity struct {
	Username  string
	Groups    []string
	SessionID string
	// Kind is the session's: KindSession (a sign-in), KindToken (an API
	// token) or KindFederated (a CI job's, from its ID token).
	Kind string
	// ExpiresAt is when the session ends; sessions started from this one
	// end by then too.
	ExpiresAt time.Time
}

// KubeUser is the impersonated Kubernetes username.
func (i Identity) KubeUser() string { return UserPrefix + i.Username }

// KubeGroups are the impersonated Kubernetes groups.
func (i Identity) KubeGroups() []string {
	groups := make([]string, 0, len(i.Groups)+1)
	for _, g := range i.Groups {
		groups = append(groups, GroupPrefix+g)
	}
	return append(groups, "system:authenticated")
}

// Store keeps Users' password hashes and sessions as Secrets in Namespace.
type Store struct {
	Client    client.Client
	Namespace string
	// SessionTTL is how long a sign-in's session lasts unused, and
	// SessionMaxAge the longest it lasts (DefaultSession*).
	SessionTTL    time.Duration
	SessionMaxAge time.Duration
	// Settings, if set, are asked for both first (the Settings page's, or
	// the install's).
	Settings *settings.Live
	Now      func() time.Time

	mu    sync.Mutex
	cache map[string]cachedIdentity
}

type cachedIdentity struct {
	identity Identity
	until    time.Time
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Store) ttl() time.Duration {
	if s.Settings != nil {
		if d := s.Settings.Current().Duration(settings.SessionTTL); d > 0 {
			return d
		}
	}
	if s.SessionTTL > 0 {
		return s.SessionTTL
	}
	return DefaultSessionTTL
}

func (s *Store) maxAge() time.Duration {
	if s.Settings != nil {
		if d := s.Settings.Current().Duration(settings.SessionMaxAge); d > 0 {
			return d
		}
	}
	if s.SessionMaxAge > 0 {
		return s.SessionMaxAge
	}
	return DefaultSessionMaxAge
}

// extendEvery is the least a session's end moves at once, so a session in
// use is written to at most about once an hour (as its last-used time is).
func (s *Store) extendEvery() time.Duration {
	return min(lastUsedEvery, s.ttl()/2)
}

// cookieUntil is how long a browser keeps a new session's cookie: as long
// as the session could last, as the host enforces its end.
func (s *Store) cookieUntil() time.Time {
	return s.now().Add(s.maxAge()).UTC().Truncate(time.Second)
}

func passwordSecretName(username string) string { return "hyve-password-" + username }
func sessionSecretName(id string) string        { return "hyve-session-" + id }

func ownerRef(u *hyvev1alpha1.User) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: hyvev1alpha1.GroupVersion.String(),
		Kind:       "User",
		Name:       u.Name,
		UID:        u.UID,
	}
}

// getUser returns the named User.
func (s *Store) getUser(ctx context.Context, username string) (*hyvev1alpha1.User, error) {
	var u hyvev1alpha1.User
	if err := s.Client.Get(ctx, client.ObjectKey{Name: username}, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

// checkPassword verifies username's password.
// LoginName is the username a sign-in names: the identifier itself, or,
// for an email address, the one user with that address (any case). An
// address no user, or more than one, has is returned as it is, and fails
// as an unknown username would.
func (s *Store) LoginName(ctx context.Context, identifier string) (string, error) {
	identifier = strings.TrimSpace(identifier)
	if !strings.Contains(identifier, "@") {
		return identifier, nil
	}
	var list hyvev1alpha1.UserList
	if err := s.Client.List(ctx, &list); err != nil {
		return "", err
	}
	found := ""
	for i := range list.Items {
		if strings.EqualFold(list.Items[i].Spec.Email, identifier) {
			if found != "" {
				return identifier, nil
			}
			found = list.Items[i].Name
		}
	}
	if found == "" {
		return identifier, nil
	}
	return found, nil
}

func (s *Store) checkPassword(ctx context.Context, username, password string) (*hyvev1alpha1.User, error) {
	if !ValidUsername(username) {
		// Spend the same time as a real comparison.
		_ = bcrypt.CompareHashAndPassword(dummyHash(), []byte(password))
		return nil, ErrInvalidCredentials
	}
	u, err := s.getUser(ctx, username)
	if apierrors.IsNotFound(err) {
		// Spend the same time as a real comparison.
		_ = bcrypt.CompareHashAndPassword(dummyHash(), []byte(password))
		return nil, ErrInvalidCredentials
	}
	if err != nil {
		return nil, err
	}
	var sec corev1.Secret
	err = s.Client.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: passwordSecretName(username)}, &sec)
	if apierrors.IsNotFound(err) {
		_ = bcrypt.CompareHashAndPassword(dummyHash(), []byte(password))
		return nil, ErrInvalidCredentials
	}
	if err != nil {
		return nil, err
	}
	if bcrypt.CompareHashAndPassword(sec.Data[keyHash], []byte(password)) != nil {
		return nil, ErrInvalidCredentials
	}
	if u.Spec.Disabled {
		return nil, ErrInvalidCredentials
	}
	return u, nil
}

// dummyHash is compared against when there's no real hash, so a missing
// user takes as long as a wrong password. Computed lazily: bcrypt at cost 12
// takes a noticeable fraction of a second, and every CLI run links this
// package.
var dummyHash = sync.OnceValue(func() []byte {
	h, _ := bcrypt.GenerateFromPassword([]byte("not-a-real-password"), bcryptCost)
	return h
})

// Login checks a username and password and returns a new session. When the
// User must change its password, newPassword has to be given; it's set
// before the session is issued.
func (s *Store) Login(ctx context.Context, username, password, newPassword string) (token string, expiresAt time.Time, err error) {
	u, err := s.checkPassword(ctx, username, password)
	if err != nil {
		return "", time.Time{}, err
	}
	if u.Spec.MustChangePassword || newPassword != "" {
		if newPassword == "" {
			return "", time.Time{}, ErrMustChangePassword
		}
		if newPassword == password {
			return "", time.Time{}, fmt.Errorf("%w: it must differ from the current one", ErrInvalidNewPassword)
		}
		if err := ValidatePassword(newPassword); err != nil {
			return "", time.Time{}, fmt.Errorf("%w: %v", ErrInvalidNewPassword, err)
		}
		if err := s.SetPassword(ctx, username, newPassword); err != nil {
			return "", time.Time{}, err
		}
		if u, err = s.getUser(ctx, username); err != nil {
			return "", time.Time{}, err
		}
	}
	token, expiresAt, err = s.createSessionWithGroups(ctx, u, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	s.recordLogin(ctx, u)
	return token, expiresAt, nil
}

// recordLogin sets the User's last sign-in time.
func (s *Store) recordLogin(ctx context.Context, u *hyvev1alpha1.User) {
	now := metav1.NewTime(s.now())
	patch := client.MergeFrom(u.DeepCopy())
	u.Status.LastLogin = &now
	if err := s.Client.Status().Patch(ctx, u, patch); err != nil {
		log.Printf("signin: recording last login for %s: %v", u.Name, err)
	}
}

// SetPassword stores a new bcrypt hash for username and clears
// MustChangePassword.
func (s *Store) SetPassword(ctx context.Context, username, password string) error {
	if err := ValidatePassword(password); err != nil {
		return err
	}
	u, err := s.getUser(ctx, username)
	if err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return err
	}
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: passwordSecretName(username)}}
	err = s.Client.Get(ctx, client.ObjectKeyFromObject(sec), sec)
	switch {
	case apierrors.IsNotFound(err):
		sec.Labels = map[string]string{labelPasswordFor: username}
		sec.OwnerReferences = []metav1.OwnerReference{ownerRef(u)}
		sec.Type = corev1.SecretTypeOpaque
		sec.Data = map[string][]byte{keyHash: hash}
		if err := s.Client.Create(ctx, sec); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		sec.Data = map[string][]byte{keyHash: hash}
		if err := s.Client.Update(ctx, sec); err != nil {
			return err
		}
	}
	if u.Spec.MustChangePassword {
		patch := client.MergeFrom(u.DeepCopy())
		u.Spec.MustChangePassword = false
		return s.Client.Patch(ctx, u, patch)
	}
	return nil
}

// NewSession starts another session for a signed-in user, without a
// password: `hyve ui` signs the browser in this way, with its own session
// so signing out of one leaves the other.
func (s *Store) NewSession(ctx context.Context, ident Identity) (string, time.Time, error) {
	u, err := s.getUser(ctx, ident.Username)
	if apierrors.IsNotFound(err) {
		return "", time.Time{}, ErrInvalidSession
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if u.Spec.Disabled {
		return "", time.Time{}, ErrInvalidSession
	}
	// Keep the identity provider's groups the first session came with.
	own := map[string]bool{}
	for _, g := range u.Spec.Groups {
		own[g] = true
	}
	var extra []string
	for _, g := range ident.Groups {
		if !own[g] {
			extra = append(extra, g)
		}
	}
	// One from an API token or a CI job's session ends with it, so a
	// short-lived one can't outlive itself; one from a sign-in gets the
	// full TTL, as when `hyve ui` and `hyve login` hand a session between
	// the CLI and the browser.
	var opts sessionOptions
	if ident.Kind != "" {
		opts.notAfter = ident.ExpiresAt
	}
	return s.createSession(ctx, u, extra, opts)
}

// createSessionWithGroups starts a session for u; groups (from the
// identity provider) are added to the User's own for its lifetime.
func (s *Store) createSessionWithGroups(ctx context.Context, u *hyvev1alpha1.User, groups []string) (string, time.Time, error) {
	return s.createSession(ctx, u, groups, sessionOptions{})
}

// sessionOptions change how createSession makes a session.
type sessionOptions struct {
	// ttl replaces the store's session TTL.
	ttl time.Duration
	// notAfter, when set, is the latest it may end: a session started
	// from another (hyve ui's, from the CLI's) ends with it.
	notAfter time.Time
	// annotations are kept on its Secret (a CI job's session kind and
	// where it came from).
	annotations map[string]string
}

func (s *Store) createSession(ctx context.Context, u *hyvev1alpha1.User, groups []string, opts sessionOptions) (string, time.Time, error) {
	token, id, hash, err := newSessionToken()
	if err != nil {
		return "", time.Time{}, err
	}
	ttl := s.ttl()
	if opts.ttl > 0 {
		ttl = opts.ttl
	}
	now := s.now().UTC().Truncate(time.Second)
	expiresAt := now.Add(ttl)
	notAfter := now.Add(s.maxAge())
	if !opts.notAfter.IsZero() && opts.notAfter.Before(notAfter) {
		notAfter = opts.notAfter.UTC().Truncate(time.Second)
	}
	if notAfter.Before(expiresAt) {
		expiresAt = notAfter
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       s.Namespace,
			Name:            sessionSecretName(id),
			Labels:          map[string]string{labelSessionFor: u.Name},
			Annotations:     annotateClient(ctx, opts.annotations),
			OwnerReferences: []metav1.OwnerReference{ownerRef(u)},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			keyHash:      []byte(hash),
			keyExpiresAt: []byte(expiresAt.Format(time.RFC3339)),
			keyNotAfter:  []byte(notAfter.Format(time.RFC3339)),
		},
	}
	if len(groups) > 0 {
		sec.Data[keyGroups] = []byte(strings.Join(groups, "\n"))
	}
	if err := s.Client.Create(ctx, sec); err != nil {
		return "", time.Time{}, err
	}
	return token, expiresAt, nil
}

// Lookup returns the identity behind a session token.
func (s *Store) Lookup(ctx context.Context, token string) (Identity, error) {
	id, secret, ok := parseSessionToken(token)
	if !ok {
		return Identity{}, ErrInvalidSession
	}
	hash := hashSecret(secret)
	now := s.now()

	s.mu.Lock()
	if c, ok := s.cache[hash]; ok && now.Before(c.until) {
		s.mu.Unlock()
		return c.identity, nil
	}
	s.mu.Unlock()

	var sec corev1.Secret
	err := s.Client.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: sessionSecretName(id)}, &sec)
	if apierrors.IsNotFound(err) {
		return Identity{}, ErrInvalidSession
	}
	if err != nil {
		return Identity{}, err
	}
	if !hashesEqual(string(sec.Data[keyHash]), hash) {
		return Identity{}, ErrInvalidSession
	}
	expiresAt, err := time.Parse(time.RFC3339, string(sec.Data[keyExpiresAt]))
	if err != nil || !now.Before(expiresAt) {
		return Identity{}, ErrInvalidSession
	}
	username := sec.Labels[labelSessionFor]
	u, err := s.getUser(ctx, username)
	if apierrors.IsNotFound(err) {
		return Identity{}, ErrInvalidSession
	}
	if err != nil {
		return Identity{}, err
	}
	if u.Spec.Disabled {
		return Identity{}, ErrInvalidSession
	}
	kind := sessionKind(&sec)
	if kind == KindSession {
		expiresAt = s.slide(ctx, &sec, expiresAt)
	}
	ident := Identity{Username: u.Name, Groups: append([]string(nil), u.Spec.Groups...), SessionID: id, Kind: kind, ExpiresAt: expiresAt}
	s.noteUse(&sec)
	for _, g := range strings.Split(string(sec.Data[keyGroups]), "\n") {
		if g != "" && !slices.Contains(ident.Groups, g) {
			ident.Groups = append(ident.Groups, g)
		}
	}

	until := now.Add(identityCacheTTL)
	if expiresAt.Before(until) {
		until = expiresAt
	}
	s.mu.Lock()
	if s.cache == nil {
		s.cache = map[string]cachedIdentity{}
	}
	s.cache[hash] = cachedIdentity{identity: ident, until: until}
	s.mu.Unlock()
	return ident, nil
}

// slide moves a sign-in session's end to SessionTTL from now, no later
// than its notAfter, when that's at least extendEvery later than now, and
// returns its end. A session from before sessions slid has no notAfter:
// its creation plus SessionMaxAge is used. A failed write leaves the end
// where it was.
func (s *Store) slide(ctx context.Context, sec *corev1.Secret, expiresAt time.Time) time.Time {
	notAfter, err := time.Parse(time.RFC3339, string(sec.Data[keyNotAfter]))
	if err != nil {
		notAfter = sec.CreationTimestamp.Add(s.maxAge())
	}
	next := s.now().UTC().Truncate(time.Second).Add(s.ttl())
	if notAfter.Before(next) {
		next = notAfter.UTC().Truncate(time.Second)
	}
	if next.Sub(expiresAt) < s.extendEvery() {
		return expiresAt
	}
	patch := []byte(fmt.Sprintf(`{"data":{%q:%q}}`, keyExpiresAt, base64.StdEncoding.EncodeToString([]byte(next.Format(time.RFC3339)))))
	if err := s.Client.Patch(ctx, sec, client.RawPatch(types.MergePatchType, patch)); err != nil {
		log.Printf("signin: extending session %s: %v", sec.Name, err)
		return expiresAt
	}
	return next
}

// Logout deletes the session behind token.
func (s *Store) Logout(ctx context.Context, token string) error {
	id, secret, ok := parseSessionToken(token)
	if !ok {
		return ErrInvalidSession
	}
	s.forget(hashSecret(secret))
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: sessionSecretName(id)}}
	return client.IgnoreNotFound(s.Client.Delete(ctx, sec))
}

// removePassword deletes username's password and ends the sessions it
// started (API tokens stay), for a User that signs in through the identity
// provider from now on.
func (s *Store) removePassword(ctx context.Context, username string) error {
	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: passwordSecretName(username)}}
	if err := client.IgnoreNotFound(s.Client.Delete(ctx, sec)); err != nil {
		return err
	}
	return s.RevokeSessions(ctx, username, "")
}

// RevokeSessions deletes every session of username except keepID. API
// tokens stay: they're revoked one by one (RevokeToken), or stop working
// when the user is disabled.
func (s *Store) RevokeSessions(ctx context.Context, username, keepID string) error {
	var list corev1.SecretList
	if err := s.Client.List(ctx, &list, client.InNamespace(s.Namespace), client.MatchingLabels{labelSessionFor: username}); err != nil {
		return err
	}
	for i := range list.Items {
		sec := &list.Items[i]
		if (keepID != "" && sec.Name == sessionSecretName(keepID)) || sec.Labels[labelTokenName] != "" {
			continue
		}
		s.forget(string(sec.Data[keyHash]))
		if err := client.IgnoreNotFound(s.Client.Delete(ctx, sec)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) forget(hash string) {
	s.mu.Lock()
	delete(s.cache, hash)
	s.mu.Unlock()
}

// DeleteExpiredSessions removes session Secrets past their expiry.
func (s *Store) DeleteExpiredSessions(ctx context.Context) error {
	var list corev1.SecretList
	if err := s.Client.List(ctx, &list, client.InNamespace(s.Namespace), client.HasLabels{labelSessionFor}); err != nil {
		return err
	}
	now := s.now()
	for i := range list.Items {
		sec := &list.Items[i]
		expiresAt, err := time.Parse(time.RFC3339, string(sec.Data[keyExpiresAt]))
		if err == nil && now.Before(expiresAt) {
			continue
		}
		if err := client.IgnoreNotFound(s.Client.Delete(ctx, sec)); err != nil {
			return err
		}
	}
	return nil
}

// SetBootstrapAdminEmail gives the admin User email, so it can sign in
// with it and get password resets, when it has none: an address set since
// (or cleared on purpose to another) is left alone.
func (s *Store) SetBootstrapAdminEmail(ctx context.Context, email string) error {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil
	}
	u, err := s.getUser(ctx, BootstrapAdmin)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	if u.Spec.Email != "" {
		return nil
	}
	patch := []byte(fmt.Sprintf(`{"spec":{"email":%q}}`, email))
	return s.Client.Patch(ctx, u, client.RawPatch(types.MergePatchType, patch))
}

// EnsureBootstrapAdmin creates the admin User on first start, as Rancher
// creates its admin: the password comes from bootstrapSecret's
// "bootstrapPassword" key, which is generated if the Secret doesn't exist,
// and must be changed at first sign-in. It does nothing once admin exists.
func (s *Store) EnsureBootstrapAdmin(ctx context.Context, bootstrapSecret string) error {
	_, err := s.getUser(ctx, BootstrapAdmin)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}

	sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: bootstrapSecret}}
	err = s.Client.Get(ctx, client.ObjectKeyFromObject(sec), sec)
	switch {
	case apierrors.IsNotFound(err):
		pw, err := randomPassword()
		if err != nil {
			return err
		}
		sec.Type = corev1.SecretTypeOpaque
		sec.Data = map[string][]byte{keyBootstrap: []byte(pw)}
		if err := s.Client.Create(ctx, sec); err != nil {
			return err
		}
		log.Printf("signin: generated the bootstrap password for %q; read it with: kubectl get secret -n %s %s -o go-template='{{.data.%s|base64decode}}'",
			BootstrapAdmin, s.Namespace, bootstrapSecret, keyBootstrap)
	case err != nil:
		return err
	}
	password := string(sec.Data[keyBootstrap])
	if len(password) == 0 {
		return fmt.Errorf("secret %s/%s has no %s", s.Namespace, bootstrapSecret, keyBootstrap)
	}

	u := &hyvev1alpha1.User{
		ObjectMeta: metav1.ObjectMeta{Name: BootstrapAdmin},
		Spec:       hyvev1alpha1.UserSpec{DisplayName: "Default Admin", MustChangePassword: true},
	}
	if err := s.Client.Create(ctx, u); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	// SetPassword clears MustChangePassword, so set it again afterwards.
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return err
	}
	if u, err = s.getUser(ctx, BootstrapAdmin); err != nil {
		return err
	}
	pwSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       s.Namespace,
			Name:            passwordSecretName(BootstrapAdmin),
			Labels:          map[string]string{labelPasswordFor: BootstrapAdmin},
			OwnerReferences: []metav1.OwnerReference{ownerRef(u)},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{keyHash: hash},
	}
	if err := s.Client.Create(ctx, pwSec); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	log.Printf("signin: created User %q; it must change its password at first sign-in", BootstrapAdmin)
	return nil
}
