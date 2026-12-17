// Package host is `hyve host`: hyve's host endpoint, the server that stands
// in for Rancher's (docs: how-it-works): sign-in, the management cluster's API at
// /k8s/clusters/local, the tunnel child clusters' cattle-cluster-agents
// dial (/v3/connect), their APIs through it at /k8s/clusters/<id>, and
// hyve's own UI at / (--ui).
package host

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	hyvev1alpha1 "github.com/cbridges1/hyve/internal/apis/hyve/v1alpha1"
	"github.com/cbridges1/hyve/internal/audit"
	"github.com/cbridges1/hyve/internal/email"
	"github.com/cbridges1/hyve/internal/hostapi"
	"github.com/cbridges1/hyve/internal/importer"
	"github.com/cbridges1/hyve/internal/install"
	"github.com/cbridges1/hyve/internal/kube"
	"github.com/cbridges1/hyve/internal/settings"
	"github.com/cbridges1/hyve/internal/shell"
	"github.com/cbridges1/hyve/internal/signin"
	"github.com/cbridges1/hyve/internal/tunnel"
	"github.com/cbridges1/hyve/internal/webui"
)

// Version is reported by /v1-public/hyve; set by the root command.
var Version = "dev"

var (
	listenAddr      string
	tlsCertFile     string
	tlsKeyFile      string
	namespace       string
	sessionTTL      time.Duration
	sessionMaxAge   time.Duration
	adminEmail      string
	bootstrapSecret string
	caCertsFile     string
	localUser       string
	trustedProxies  []string
	serveUI         bool
	publicURL       string
	oidcCfg         signin.OIDCConfig
	noPasswords     bool
	shellImage      string
	smtp            email.Settings
)

// Cmd is `hyve host`.
var Cmd = &cobra.Command{
	Use:   "host",
	Short: "hyve's host endpoint: sign-in, the agent tunnel, the proxy and the UI",
}

var runCmd = &cobra.Command{
	Use:   "run",
	Short: "Serve sign-in, the agent tunnel and the /k8s/clusters proxy",
	Long: `Runs hyve's host endpoint. Users sign in with a username and password
(hyve.io User objects; password hashes and sessions are Secrets in
--namespace), or through an OpenID Connect provider with --oidc-issuer
(the client secret comes from $HYVE_OIDC_CLIENT_SECRET), and the CLI and UI reach the management cluster through
/k8s/clusters/local as the signed-in user, impersonated as hyve:<username>.

On first start it creates the User "admin", with the password in the
--bootstrap-secret Secret's bootstrapPassword key (generated if the Secret
doesn't exist). The password must be changed at first sign-in.

Run it in the cluster it manages; it uses the in-cluster config, or
KUBECONFIG outside a cluster.`,
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		return run(cmd.Context())
	},
}

func init() {
	ns := os.Getenv("POD_NAMESPACE")
	if ns == "" {
		ns = "hyve-system"
	}
	runCmd.Flags().StringVar(&listenAddr, "listen", ":8443", "address to listen on")
	runCmd.Flags().StringVar(&tlsCertFile, "tls-cert", "", "TLS certificate file (serves plain HTTP when unset, for use behind a TLS-terminating ingress)")
	runCmd.Flags().StringVar(&tlsKeyFile, "tls-key", "", "TLS key file")
	runCmd.Flags().StringVar(&namespace, "namespace", ns, "namespace holding password and session Secrets (default: $POD_NAMESPACE or hyve-system)")
	runCmd.Flags().DurationVar(&sessionTTL, "session-ttl", signin.DefaultSessionTTL, "how long a sign-in lasts unused (each use extends it)")
	runCmd.Flags().DurationVar(&sessionMaxAge, "session-max-age", signin.DefaultSessionMaxAge, "the longest a sign-in lasts, however much it's used")
	runCmd.Flags().StringVar(&bootstrapSecret, "bootstrap-secret", "bootstrap-secret", "Secret holding the first admin's bootstrapPassword")
	runCmd.Flags().StringVar(&adminEmail, "admin-email", "", "the admin user's email address, set when it has none: it can sign in with it and get password resets")
	runCmd.Flags().BoolVar(&serveUI, "ui", false, "serve hyve's own UI at / (built into the binary with 'task ui')")
	runCmd.Flags().StringSliceVar(&trustedProxies, "trusted-proxies", nil, "addresses or CIDRs of proxies in front of the host (an ingress, a tunnel) whose X-Forwarded-For is believed, so sign-in limits see each client's own address")
	runCmd.Flags().StringVar(&localUser, "local-user", "", "sign browsers at 127.0.0.1 or localhost in as this user without a password (local mode only: never on a host others can reach)")
	f := runCmd.Flags()
	f.StringVar(&publicURL, "public-url", "", "the host's address as browsers reach it (needed for single sign-in's callback, and for the link in password-reset emails)")
	f.StringVar(&oidcCfg.Issuer, "oidc-issuer", "", "turns on single sign-in: the OpenID Connect issuer URL")
	f.StringVar(&oidcCfg.ClientID, "oidc-client-id", "", "the OIDC client ID")
	f.StringVar(&oidcCfg.DisplayName, "oidc-display-name", "", `the provider's name on the sign-in page ("Sign in with ...")`)
	f.StringSliceVar(&oidcCfg.Scopes, "oidc-scopes", nil, "scopes besides openid (default profile,email)")
	f.StringVar(&oidcCfg.GroupsClaim, "oidc-groups-claim", "groups", "the ID token claim holding the user's groups")
	f.StringVar(&oidcCfg.UsernameClaim, "oidc-username-claim", "preferred_username", "the ID token claim a new user's name comes from (then the email's local part)")
	f.StringSliceVar(&oidcCfg.AllowedDomains, "oidc-allowed-domains", nil, "admit only verified emails in these domains")
	f.StringSliceVar(&oidcCfg.AllowedGroups, "oidc-allowed-groups", nil, "admit only users in at least one of these groups")
	f.BoolVar(&audit.Enabled, "audit-log", true, "write a JSON line to stdout for each request proxied to a cluster (user, groups, cluster, verb, path, status)")
	f.StringVar(&shellImage, "shell-image", shell.DefaultImage, "image for the UI's kubectl shell (kubectl, helm, k9s; empty turns the shell off)")
	f.BoolVar(&noPasswords, "no-passwords", false, "turn password sign-in off, leaving single sign-in (the bootstrap admin then can't sign in)")
	f.StringVar(&smtp.Host, "smtp-host", "", "SMTP relay for password resets and account emails, saved on first start only: after that the UI's Settings page owns it (the password comes from $HYVE_SMTP_PASSWORD)")
	f.IntVar(&smtp.Port, "smtp-port", 587, "the SMTP relay's port (see --smtp-host)")
	f.StringVar(&smtp.Username, "smtp-username", "", "the SMTP relay's username; none for an anonymous relay (see --smtp-host)")
	f.BoolVar(&smtp.UseTLS, "smtp-tls", false, "implicit TLS, usually port 465; otherwise STARTTLS when offered (see --smtp-host)")
	f.StringVar(&smtp.FromAddress, "smtp-from-address", "", "the From: address of hyve's emails (see --smtp-host)")
	f.StringVar(&smtp.FromName, "smtp-from-name", "", `the From: name of hyve's emails (default "hyve"; see --smtp-host)`)
	runCmd.Flags().StringVar(&caCertsFile, "cacerts", "", "PEM CA the host's certificate chains to, for agents to pin (leave unset for a publicly trusted certificate)")
	Cmd.AddCommand(runCmd)
}

func run(ctx context.Context) error {
	if (tlsCertFile == "") != (tlsKeyFile == "") {
		return errors.New("--tls-cert and --tls-key go together")
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := ctrl.GetConfig()
	if err != nil {
		return fmt.Errorf("loading the cluster config: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := hyvev1alpha1.AddToScheme(scheme); err != nil {
		return err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("creating a client: %w", err)
	}

	// The Settings page's settings, else the install's (the chart's
	// values), else these flags.
	live := &settings.Live{Reader: c, Namespace: namespace, Fallback: settings.Values{
		settings.SessionTTL:     sessionTTL.String(),
		settings.SessionMaxAge:  sessionMaxAge.String(),
		settings.AuditLog:       strconv.FormatBool(audit.Enabled),
		settings.ShellImage:     shellImage,
		settings.TrustedProxies: strings.Join(trustedProxies, ","),
		settings.PublicURL:      publicURL,
	}}
	store := &signin.Store{Client: c, Namespace: namespace, SessionTTL: sessionTTL, SessionMaxAge: sessionMaxAge, Settings: live}
	if err := store.EnsureBootstrapAdmin(ctx, bootstrapSecret); err != nil {
		return fmt.Errorf("creating the bootstrap admin: %w", err)
	}
	if err := store.SetBootstrapAdminEmail(ctx, adminEmail); err != nil {
		return fmt.Errorf("setting the admin's email: %w", err)
	}
	proxy, err := signin.NewLocalProxy(cfg, store)
	if err != nil {
		return fmt.Errorf("building the /k8s/clusters/local proxy: %w", err)
	}
	srv := signin.NewServer(store, proxy, Version)
	srv.LocalUser = localUser
	srv.NoPasswords = noPasswords
	for _, p := range trustedProxies {
		pfx, err := settings.ParsePrefix(p)
		if err != nil {
			return fmt.Errorf("--trusted-proxies: %w", err)
		}
		srv.TrustedProxies = append(srv.TrustedProxies, pfx)
	}
	srv.PublicURL = publicURL
	srv.Settings = live
	// The setting decides, --audit-log being its fallback.
	audit.EnabledFunc = func() bool { return live.Current().Bool(settings.AuditLog) }
	audit.Enabled = true
	if smtp.Host != "" {
		// From the environment, so it's never on the command line.
		smtp.Password = os.Getenv("HYVE_SMTP_PASSWORD")
		if err := store.SeedEmailSettings(ctx, smtp); err != nil {
			log.Printf("host: saving the --smtp-* settings: %v; set SMTP up on the Settings page instead", err)
		}
	}
	users, err := cache.New(cfg, cache.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("creating the User cache: %w", err)
	}
	go func() {
		if err := users.Start(ctx); err != nil {
			log.Printf("host: the User cache stopped: %v", err)
		}
	}()
	go func() {
		if err := srv.RunUserNotices(ctx, users); err != nil {
			log.Printf("host: account emails stopped: %v", err)
		}
	}()
	if oidcCfg.Issuer != "" {
		if oidcCfg.ClientID == "" || publicURL == "" {
			return errors.New("--oidc-issuer needs --oidc-client-id and --public-url")
		}
		// From the environment, so it's never on the command line.
		oidcCfg.ClientSecret = os.Getenv("HYVE_OIDC_CLIENT_SECRET")
		oidcCfg.PublicURL = publicURL
		srv.OIDC = &signin.OIDC{Config: oidcCfg, Store: store}
		log.Printf("host: single sign-in through %s", oidcCfg.Issuer)
	} else if noPasswords {
		log.Printf("host: --no-passwords counts only while single sign-on is set up (on the Settings page); passwords work until then")
	}
	if localUser != "" {
		log.Printf("host: browsers at 127.0.0.1 or localhost are signed in as %s without a password", localUser)
	}
	caCerts := ""
	if caCertsFile != "" {
		b, err := os.ReadFile(caCertsFile)
		if err != nil {
			return err
		}
		caCerts = string(b)
	}
	tun := tunnel.NewServer(&tunnel.Registry{Client: c, Namespace: namespace}, caCerts)
	children := &tunnel.Proxy{Server: tun, Authenticate: func(r *http.Request) (tunnel.Identity, bool) {
		return srv.SessionIdentity(r)
	}, Direct: func(ctx context.Context, id string) (*rest.Config, error) {
		// <environment>.<name>: the CAPI kubeconfig, for clusters whose
		// agent can't reach this host (push delivery).
		ns, name, ok := strings.Cut(id, ".")
		if !ok {
			return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "clusters"}, id)
		}
		var sec corev1.Secret
		if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-kubeconfig"}, &sec); err != nil {
			return nil, err
		}
		// Only the Secret Cluster API (or hyve's import) keeps for the
		// cluster, and only inline credentials: the host reads it with its
		// own access, so a file path or command in it would be the host's.
		if sec.Type != importer.KubeconfigSecretType || sec.Labels[importer.ClusterNameLabel] != name {
			return nil, apierrors.NewNotFound(schema.GroupResource{Resource: "clusters"}, id)
		}
		return kube.InlineRESTConfig(sec.Data["value"])
	}}
	api := &hostapi.API{Config: cfg, Identify: srv.SessionIdentity, DefaultTemplateNamespace: install.DefaultTemplateNamespace,
		Child: func(id string, ident signin.Identity) (*rest.Config, error) {
			return children.RESTConfig(id, ident), nil
		},
		ChildAdmin: children.AdminConfig,
	}
	children.Authorize = func(ctx context.Context, ident tunnel.Identity, id string) error {
		si, ok := ident.(signin.Identity)
		if !ok {
			return apierrors.NewForbidden(schema.GroupResource{Group: "cluster.x-k8s.io", Resource: "clusters"}, id, errors.New("not a signed-in user"))
		}
		return api.MayReach(ctx, si, id)
	}
	// Turned off by an empty image, on the Settings page or the install.
	api.Shells = &shell.Manager{ImageFunc: func() string { return live.Current().String(settings.ShellImage) }}
	srv.Routes = func(mux *http.ServeMux) {
		tun.Register(mux)
		mux.Handle("/k8s/clusters/", children)
		api.Register(mux)
	}
	if serveUI {
		if !webui.Built() {
			log.Printf("host: --ui is set, but this binary was built without the UI; / says so")
		}
		srv.UI = webui.Handler()
	}
	go srv.RunSessionCleanup(ctx, 10*time.Minute)

	httpSrv := &http.Server{
		Addr:              listenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}
	errCh := make(chan error, 1)
	go func() {
		log.Printf("host: listening on %s (namespace %s)", listenAddr, namespace)
		if tlsCertFile != "" {
			errCh <- httpSrv.ListenAndServeTLS(tlsCertFile, tlsKeyFile)
		} else {
			log.Printf("host: serving plain HTTP; put a TLS-terminating ingress in front")
			errCh <- httpSrv.ListenAndServe()
		}
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return httpSrv.Shutdown(shutdownCtx)
	}
}
