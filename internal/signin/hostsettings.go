package signin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"

	"github.com/cbridges1/hyve/internal/settings"
)

// HostSetting is one of GET /v1/settings/host's settings: its value now,
// the install's, and where the value comes from (override: the Settings
// page; install: the chart's values; default: the host's own).
type HostSetting struct {
	Key     settings.Key    `json:"key"`
	Kind    settings.Kind   `json:"kind"`
	Value   string          `json:"value"`
	Install string          `json:"install"`
	Source  settings.Source `json:"source"`
	// Controller says saving it restarts the controller to apply it.
	Controller bool `json:"controller,omitempty"`
	// Empty says it may be set to nothing.
	Empty bool `json:"empty,omitempty"`
}

// HostSettings is GET and PUT /v1/settings/host.
type HostSettings struct {
	Settings []HostSetting `json:"settings"`
}

// HostSettingsUpdate is PUT /v1/settings/host: values to set, and settings
// to put back to the install's value.
type HostSettingsUpdate struct {
	Set   map[settings.Key]string `json:"set"`
	Reset []settings.Key          `json:"reset"`
}

func hostSettingsView(snap settings.Snapshot) HostSettings {
	out := HostSettings{Settings: []HostSetting{}}
	for _, d := range settings.Defs {
		v, src := snap.Get(d.Key)
		out.Settings = append(out.Settings, HostSetting{
			Key: d.Key, Kind: d.Kind, Value: v, Install: snap.InstallValue(d.Key), Source: src,
			Controller: d.Controller, Empty: d.Empty,
		})
	}
	return out
}

// mayHostSettings checks, as the caller, verb on the OverridesSecret
// Secret, writing the error response when the answer is no.
func (s *Server) mayHostSettings(w http.ResponseWriter, r *http.Request, verb string) (Identity, bool) {
	ident, ok := s.authenticate(w, r)
	if !ok {
		return Identity{}, false
	}
	if s.Settings == nil {
		writeError(w, http.StatusNotFound, "NotFound", "this host has no adjustable settings")
		return Identity{}, false
	}
	sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User:   ident.KubeUser(),
		Groups: ident.KubeGroups(),
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Namespace: s.Store.Namespace, Resource: "secrets", Name: settings.OverridesSecret, Verb: verb, Version: "v1",
		},
	}}
	if err := s.Store.Client.Create(r.Context(), sar); err != nil {
		log.Printf("signin: access review for %s on the host settings: %v", ident.Username, err)
		writeError(w, http.StatusInternalServerError, "ServerError", "couldn't check permissions")
		return Identity{}, false
	}
	if !sar.Status.Allowed {
		writeError(w, http.StatusForbidden, "Forbidden", "you can't "+verb+" the host settings")
		return Identity{}, false
	}
	return ident, true
}

func (s *Server) handleGetHostSettings(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.mayHostSettings(w, r, "get"); !ok {
		return
	}
	snap, err := settings.Load(r.Context(), s.Store.Client, s.Store.Namespace, s.Settings.Fallback)
	if err != nil {
		log.Printf("signin: reading the host settings: %v", err)
		writeError(w, http.StatusInternalServerError, "ServerError", "couldn't read the host settings")
		return
	}
	writeJSON(w, http.StatusOK, hostSettingsView(snap))
}

// handleUpdateHostSettings saves overrides and removes them. A new public
// URL has to answer as a hyve host, since agents and sign-in links go
// there.
func (s *Server) handleUpdateHostSettings(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.mayHostSettings(w, r, "update")
	if !ok {
		return
	}
	var req HostSettingsUpdate
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "InvalidBodyContent", "the request body isn't valid JSON")
		return
	}
	ctx := r.Context()
	cur, err := settings.Load(ctx, s.Store.Client, s.Store.Namespace, s.Settings.Fallback)
	if err != nil {
		log.Printf("signin: reading the host settings: %v", err)
		writeError(w, http.StatusInternalServerError, "ServerError", "couldn't read the host settings")
		return
	}
	set := settings.Values{}
	for k, v := range req.Set {
		tidy, err := settings.Validate(k, v)
		if err != nil {
			writeError(w, http.StatusUnprocessableEntity, "InvalidFormat", err.Error())
			return
		}
		set[k] = tidy
	}
	for _, k := range req.Reset {
		if _, ok := settings.Lookup(k); !ok {
			writeError(w, http.StatusUnprocessableEntity, "InvalidFormat", fmt.Sprintf("%q isn't a setting", k))
			return
		}
		if _, ok := set[k]; ok {
			writeError(w, http.StatusUnprocessableEntity, "InvalidFormat", fmt.Sprintf("%s is both set and reset", k))
			return
		}
	}

	// What it would be.
	next := settings.Snapshot{Overrides: settings.Values{}, Install: cur.Install, Fallback: cur.Fallback}
	for k, v := range cur.Overrides {
		next.Overrides[k] = v
	}
	for _, k := range req.Reset {
		delete(next.Overrides, k)
	}
	for k, v := range set {
		next.Overrides[k] = v
	}
	if ttl, maxAge := next.Duration(settings.SessionTTL), next.Duration(settings.SessionMaxAge); ttl > 0 && maxAge > 0 && ttl > maxAge {
		writeError(w, http.StatusUnprocessableEntity, "InvalidFormat",
			fmt.Sprintf("a sign-in can't last %s unused when it lasts %s at most: raise the longest first",
				next.String(settings.SessionTTL), next.String(settings.SessionMaxAge)))
		return
	}
	if u := next.String(settings.PublicURL); u != "" && u != cur.String(settings.PublicURL) {
		if err := checkHostURL(ctx, u); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "InvalidFormat", err.Error())
			return
		}
	}

	if err := settings.Save(ctx, s.Store.Client, s.Store.Namespace, set, req.Reset); err != nil {
		log.Printf("signin: saving the host settings: %v", err)
		writeError(w, http.StatusInternalServerError, "ServerError", "couldn't save the host settings")
		return
	}
	s.Settings.Forget()
	var changed []string
	for k, v := range set {
		changed = append(changed, fmt.Sprintf("%s=%q", k, v))
	}
	for _, k := range req.Reset {
		changed = append(changed, string(k)+" reset")
	}
	sort.Strings(changed)
	log.Printf("signin: %s saved the host settings: %s", ident.Username, strings.Join(changed, ", "))
	writeJSON(w, http.StatusOK, hostSettingsView(next))
}

// checkHostURL says whether u answers as a hyve host.
func checkHostURL(ctx context.Context, u string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u+"/v1-public/hyve", nil)
	if err != nil {
		return fmt.Errorf("%s isn't a URL", u)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("couldn't reach a hyve host at %s: %v", u, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var v struct {
		Kind string `json:"kind"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&v); err != nil || resp.StatusCode != http.StatusOK || v.Kind != "hyve-host" {
		return fmt.Errorf("%s doesn't answer as a hyve host (GET /v1-public/hyve)", u)
	}
	return nil
}
