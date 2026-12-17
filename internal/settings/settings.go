// Package settings holds the install-wide settings an admin can change on
// the Settings page without reinstalling: how long sign-ins last, the
// host's audit log, kubectl shell and trusted proxies, the address and
// image of the agents on child clusters, and two controller switches.
//
// Each has three layers, the first one set winning:
//
//  1. an override, saved from the Settings page in the Secret
//     OverridesSecret (only the settings that were changed there);
//  2. the install's value, from the chart's values, in the ConfigMap
//     InstallConfigMap, which every `hyve install` or `helm upgrade`
//     rewrites;
//  3. the process's own flag, for a host or controller run without the
//     chart.
//
// So the install's values are defaults: re-running the install changes
// every setting nobody overrode, and "Reset to the install's value" on the
// page removes an override.
package settings

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// InstallConfigMap holds the install's values (the chart renders it).
	InstallConfigMap = "hyve-settings-install"
	// OverridesSecret holds what was changed on the Settings page. A
	// Secret, like the host's other settings, so who may read or change it
	// is who may get or update it (admins).
	OverridesSecret = "hyve-settings"
)

// Key names a setting, as in both objects' data.
type Key string

const (
	SessionTTL          Key = "sessionTTL"
	SessionMaxAge       Key = "sessionMaxAge"
	AuditLog            Key = "auditLog"
	ShellImage          Key = "shellImage"
	TrustedProxies      Key = "trustedProxies"
	PublicURL           Key = "publicURL"
	AgentImage          Key = "agentImage"
	FleetCopyDownstream Key = "fleetCopyDownstream"
	LazyProviders       Key = "lazyProviders"
)

// Kind is how a setting's value is written.
type Kind string

const (
	KindDuration Kind = "duration" // a Go duration, such as 96h
	KindBool     Kind = "bool"     // true or false
	KindString   Kind = "string"
	KindList     Kind = "list" // comma-separated
	KindURL      Kind = "url"
)

// Def describes a setting.
type Def struct {
	Key  Key
	Kind Kind
	// Controller says the controller uses it: it restarts to apply a
	// change, in a few seconds.
	Controller bool
	// Empty says the setting may be set to nothing (an empty shell image
	// turns the shell off).
	Empty bool
}

// Defs are the settings, in the Settings page's order.
var Defs = []Def{
	{Key: SessionTTL, Kind: KindDuration},
	{Key: SessionMaxAge, Kind: KindDuration},
	{Key: AuditLog, Kind: KindBool},
	{Key: ShellImage, Kind: KindString, Empty: true},
	{Key: TrustedProxies, Kind: KindList, Empty: true},
	{Key: PublicURL, Kind: KindURL, Controller: true},
	{Key: AgentImage, Kind: KindString, Controller: true},
	{Key: FleetCopyDownstream, Kind: KindBool, Controller: true},
	{Key: LazyProviders, Kind: KindBool, Controller: true},
}

// Lookup is the setting named k.
func Lookup(k Key) (Def, bool) {
	i := slices.IndexFunc(Defs, func(d Def) bool { return d.Key == k })
	if i < 0 {
		return Def{}, false
	}
	return Defs[i], true
}

// MinSession is the shortest a sign-in may be set to last.
const MinSession = 5 * time.Minute

// Validate says what's wrong with v as k's value, and returns it tidied.
func Validate(k Key, v string) (string, error) {
	d, ok := Lookup(k)
	if !ok {
		return "", fmt.Errorf("%q isn't a setting", k)
	}
	v = strings.TrimSpace(v)
	if v == "" {
		if d.Empty {
			return "", nil
		}
		return "", fmt.Errorf("%s can't be empty", k)
	}
	switch d.Kind {
	case KindDuration:
		t, err := time.ParseDuration(v)
		if err != nil {
			return "", fmt.Errorf("%s: %q isn't a duration, such as 16h or 96h", k, v)
		}
		if t < MinSession {
			return "", fmt.Errorf("%s: at least %s", k, MinSession)
		}
		return v, nil
	case KindBool:
		b, err := strconv.ParseBool(v)
		if err != nil {
			return "", fmt.Errorf("%s: true or false", k)
		}
		return strconv.FormatBool(b), nil
	case KindList:
		var out []string
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p == "" {
				continue
			}
			if _, err := ParsePrefix(p); err != nil {
				return "", fmt.Errorf("%s: %w", k, err)
			}
			out = append(out, p)
		}
		return strings.Join(out, ","), nil
	case KindURL:
		u, err := url.Parse(v)
		if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || u.RawQuery != "" || u.Fragment != "" {
			return "", fmt.Errorf("%s: a URL such as https://hyve.example.com", k)
		}
		return strings.TrimRight(v, "/"), nil
	default:
		if strings.ContainsAny(v, " \t\r\n") {
			return "", fmt.Errorf("%s: no spaces", k)
		}
		return v, nil
	}
}

// ParsePrefix reads an address or a CIDR.
func ParsePrefix(p string) (netip.Prefix, error) {
	pfx, err := netip.ParsePrefix(p)
	if err != nil {
		addr, aerr := netip.ParseAddr(p)
		if aerr != nil {
			return netip.Prefix{}, fmt.Errorf("%q isn't an address or CIDR", p)
		}
		pfx = netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen())
	}
	return pfx.Masked(), nil
}

// Values are settings by key. A key that's there is set, even to "".
type Values map[Key]string

// Snapshot is the settings' layers at one time.
type Snapshot struct {
	Overrides Values
	Install   Values
	// Fallback is the process's own flags.
	Fallback Values
}

// Source says which layer k's value comes from.
type Source string

const (
	FromOverride Source = "override"
	FromInstall  Source = "install"
	FromDefault  Source = "default"
)

// Get is k's value and where it comes from.
func (s Snapshot) Get(k Key) (string, Source) {
	if v, ok := s.Overrides[k]; ok {
		return v, FromOverride
	}
	if v, ok := s.Install[k]; ok {
		return v, FromInstall
	}
	return s.Fallback[k], FromDefault
}

// InstallValue is k's value without the page's override.
func (s Snapshot) InstallValue(k Key) string {
	if v, ok := s.Install[k]; ok {
		return v
	}
	return s.Fallback[k]
}

// String is k's value.
func (s Snapshot) String(k Key) string {
	v, _ := s.Get(k)
	return v
}

// Bool is k's value, false when it isn't one.
func (s Snapshot) Bool(k Key) bool {
	b, _ := strconv.ParseBool(s.String(k))
	return b
}

// Duration is k's value, 0 when it isn't one.
func (s Snapshot) Duration(k Key) time.Duration {
	d, _ := time.ParseDuration(s.String(k))
	return d
}

// Prefixes is k's value as addresses and CIDRs, skipping any that aren't.
func (s Snapshot) Prefixes(k Key) []netip.Prefix {
	var out []netip.Prefix
	for _, p := range strings.Split(s.String(k), ",") {
		if pfx, err := ParsePrefix(strings.TrimSpace(p)); err == nil {
			out = append(out, pfx)
		}
	}
	return out
}

// Controller is the settings the controller uses, to see whether they
// changed.
func (s Snapshot) Controller() Values {
	out := Values{}
	for _, d := range Defs {
		if d.Controller {
			out[d.Key] = s.String(d.Key)
		}
	}
	return out
}

// Load reads both layers in namespace. One that isn't there is empty;
// one that can't be read (the reader may not get it) is an error.
func Load(ctx context.Context, r client.Reader, namespace string, fallback Values) (Snapshot, error) {
	snap := Snapshot{Overrides: Values{}, Install: Values{}, Fallback: fallback}
	var cm corev1.ConfigMap
	err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: InstallConfigMap}, &cm)
	switch {
	case err == nil:
		for k, v := range cm.Data {
			if _, ok := Lookup(Key(k)); ok {
				snap.Install[Key(k)] = v
			}
		}
	case !apierrors.IsNotFound(err):
		return snap, fmt.Errorf("reading %s: %w", InstallConfigMap, err)
	}
	var sec corev1.Secret
	err = r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: OverridesSecret}, &sec)
	switch {
	case err == nil:
		for k, v := range sec.Data {
			if _, ok := Lookup(Key(k)); ok {
				snap.Overrides[Key(k)] = string(v)
			}
		}
	case !apierrors.IsNotFound(err):
		return snap, fmt.Errorf("reading %s: %w", OverridesSecret, err)
	}
	return snap, nil
}

// Save sets the overrides in set and removes those in reset, in one write
// of the OverridesSecret Secret.
func Save(ctx context.Context, c client.Client, namespace string, set Values, reset []Key) error {
	for attempt := 0; ; attempt++ {
		sec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: OverridesSecret}}
		err := c.Get(ctx, client.ObjectKeyFromObject(sec), sec)
		create := apierrors.IsNotFound(err)
		if err != nil && !create {
			return err
		}
		if sec.Data == nil {
			sec.Data = map[string][]byte{}
		}
		for k, v := range set {
			sec.Data[string(k)] = []byte(v)
		}
		for _, k := range reset {
			delete(sec.Data, string(k))
		}
		if create {
			sec.Type = corev1.SecretTypeOpaque
			err = c.Create(ctx, sec)
		} else {
			err = c.Update(ctx, sec)
		}
		if (apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)) && attempt < 3 {
			continue
		}
		return err
	}
}

// Live is the settings as they are now, read again at most every Every
// (default 5s), so a change counts on every replica within that.
type Live struct {
	Reader    client.Reader
	Namespace string
	Fallback  Values
	Every     time.Duration

	mu   sync.Mutex
	snap *Snapshot
	at   time.Time
}

// Current is the settings, read again when they're older than Every. If
// they can't be read, they stay what they last were (the fallback at
// first).
func (l *Live) Current() Snapshot {
	l.mu.Lock()
	defer l.mu.Unlock()
	every := l.Every
	if every == 0 {
		every = 5 * time.Second
	}
	if l.snap != nil && time.Since(l.at) < every {
		return *l.snap
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	snap, err := Load(ctx, l.Reader, l.Namespace, l.Fallback)
	l.at = time.Now()
	if err != nil {
		if l.snap == nil {
			l.snap = &Snapshot{Overrides: Values{}, Install: Values{}, Fallback: l.Fallback}
		}
		return *l.snap
	}
	l.snap = &snap
	return snap
}

// Forget makes the next Current read the settings again.
func (l *Live) Forget() {
	l.mu.Lock()
	l.snap = nil
	l.mu.Unlock()
}

// ErrChanged is what WatchController returns when the controller's
// settings changed.
var ErrChanged = errors.New("the controller's settings changed; restarting to apply them")

// WatchController reads the settings every every until ctx ends, and
// returns ErrChanged once the controller's ones differ from started.
func WatchController(ctx context.Context, r client.Reader, namespace string, fallback, started Values, every time.Duration) error {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
		snap, err := Load(ctx, r, namespace, fallback)
		if err != nil {
			continue
		}
		if now := snap.Controller(); !equal(now, started) {
			return ErrChanged
		}
	}
}

func equal(a, b Values) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}
