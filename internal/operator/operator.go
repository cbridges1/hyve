// Package operator is hyve-controller: it runs on the management cluster
// and does what can't be left to the CLI (docs: how-it-works):
//
//   - templates: a mutating webhook fills in each Cluster labelled with a
//     ClusterTemplate as it's created, and a validating webhook keeps its
//     locked variables locked;
//   - delivery groups: a Fleet ClusterGroup for each ClusterTemplate and
//     each environment, which Deployments target, and each Cluster
//     labelled with its environment and name (groups.go); template
//     resources and ClusterResources from before are migrated to
//     Deployments (migrate.go);
//   - expiry: Clusters whose hyve.io/expires-at has passed are deleted;
//   - imported clusters: the ImportedCluster and ImportedControlPlane of a
//     cluster 'hyve cluster import' brought in are reported ready while
//     it answers, and deleting one detaches it (imported.go);
//   - push delivery: for a child whose fleet-agent can't reach this
//     cluster, BundleDeployments are deployed from here (push.go);
//   - Fleet's downstreamResources (Secrets copied to clusters) kept on in
//     fleet-controller (fleetcopy.go);
//   - fleet-agents trusting the host's publicly trusted certificate when
//     they reach this cluster through it (fleettls.go).
package operator

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	"github.com/cbridges1/hyve/internal/kube"
	"github.com/cbridges1/hyve/internal/resources"
	"github.com/cbridges1/hyve/internal/templates"
	"github.com/cbridges1/hyve/internal/tunnel"
)

// FieldManager is the server-side-apply field manager hyve-controller uses.
const FieldManager = "hyve-controller"

var (
	clusterGVK         = schema.GroupVersionKind{Group: "cluster.x-k8s.io", Version: "v1beta2", Kind: "Cluster"}
	templateGVK        = templates.GVR.GroupVersion().WithKind("ClusterTemplate")
	resourceGVK        = resources.ResourceGVR.GroupVersion().WithKind("Resource")
	clusterResourceGVK = resources.ClusterResourceGVR.GroupVersion().WithKind("ClusterResource")
)

func object(gvk schema.GroupVersionKind) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	return u
}

// Options for Run.
type Options struct {
	// Webhook serving: port, and where its certificate is written.
	WebhookPort int
	CertDir     string
	// The Service the webhooks are reached through, and the webhook
	// configurations to patch the generated CA into.
	ServiceName, ServiceNamespace          string
	MutatingWebhookName, ValidatingWebhook string
	// NoWebhook runs only the reconcilers.
	NoWebhook bool
	// Agent registration: hyve is the host child clusters' agents dial.
	Agents AgentOptions
	// LazyProviders adds known Cluster API providers when something first
	// needs them (local mode).
	LazyProviders bool
	// FleetImage runs push delivery's `fleet` commands; empty means the
	// image fleet-controller runs.
	FleetImage string
	// Workspace is the default template namespace: environment groups are
	// kept there, and imported clusters are reachable from it.
	Workspace string
	// FleetCopyDownstream keeps Fleet's downstreamResources on
	// (fleetcopy.go).
	FleetCopyDownstream bool
}

// Run runs hyve-controller until ctx ends.
func Run(ctx context.Context, cfg *rest.Config, o Options) error {
	lg := log.FromContext(ctx)
	if !o.NoWebhook {
		ca, err := ensureCerts(o.CertDir, o.ServiceName, o.ServiceNamespace)
		if err != nil {
			return fmt.Errorf("webhook certificate: %w", err)
		}
		if err := patchCABundles(ctx, cfg, o.MutatingWebhookName, o.ValidatingWebhook, ca); err != nil {
			return fmt.Errorf("webhook caBundle: %w", err)
		}
	}
	mgr, err := manager.New(cfg, manager.Options{
		// Secrets (CAPI kubeconfigs, agent tokens, resources' Secrets) are
		// read one at a time, never cached: the controller holds no copy of
		// the cluster's Secrets.
		Client:                 client.Options{Cache: &client.CacheOptions{DisableFor: []client.Object{&corev1.Secret{}}}},
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: ":8081",
		WebhookServer:          webhook.NewServer(webhook.Options{Port: o.WebhookPort, CertDir: o.CertDir}),
	})
	if err != nil {
		return err
	}
	if err := ctrl.NewControllerManagedBy(mgr).Named("hyve-expiry").For(object(clusterGVK)).
		Complete(&Expiry{Client: mgr.GetClient(), Now: time.Now}); err != nil {
		return err
	}
	if err := setupGroups(mgr, o.Workspace); err != nil {
		return err
	}
	if err := setupMigrate(mgr); err != nil {
		return err
	}
	if err := setupImported(mgr, o.Workspace); err != nil {
		return err
	}
	// Push delivery, for children whose agent can't reach this cluster.
	if kc, err := kube.New(cfg); err == nil && kc.HasKind("fleet.cattle.io", "v1alpha1", "BundleDeployment") {
		cs, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			return err
		}
		if err := setupPush(mgr, cs, o.FleetImage); err != nil {
			return err
		}
		if o.FleetCopyDownstream {
			if err := mgr.Add(&FleetCopyDownstream{Reader: mgr.GetAPIReader(), Client: mgr.GetClient(), Every: 5 * time.Minute}); err != nil {
				return err
			}
		}
		// Agents reach this cluster through the host, whose certificate is
		// publicly trusted when it was given no CA.
		if o.Agents.HostURL != "" && o.Agents.CACerts == "" {
			if err := mgr.Add(&FleetAgentTLS{Reader: mgr.GetAPIReader(), Client: mgr.GetClient(), HostURL: o.Agents.HostURL, Every: 5 * time.Minute}); err != nil {
				return err
			}
		}
	} else {
		lg.Info("Fleet isn't installed: push delivery is off")
	}
	if o.LazyProviders {
		kc, err := kube.New(cfg)
		if err != nil {
			return err
		}
		if err := setupLazyProviders(mgr, kc); err != nil {
			return err
		}
	}
	if o.Agents.HostURL != "" {
		if err := setupAccess(mgr); err != nil {
			return err
		}
		reg := &tunnel.Registry{Client: mgr.GetClient(), Namespace: o.Agents.Namespace}
		if err := ctrl.NewControllerManagedBy(mgr).Named("hyve-agents").For(object(clusterGVK)).
			Complete(&Agents{Client: mgr.GetClient(), Registry: reg, Options: o.Agents}); err != nil {
			return err
		}
	} else {
		lg.Info("agent registration and access are off (no host URL)")
	}
	if !o.NoWebhook {
		mgr.GetWebhookServer().Register("/mutate-cluster", &webhook.Admission{Handler: &FillCluster{Client: mgr.GetClient(), Now: time.Now}})
		mgr.GetWebhookServer().Register("/validate-cluster", &webhook.Admission{Handler: &LockedVariables{Client: mgr.GetClient()}})
		mgr.GetWebhookServer().Register("/creator-cluster", &webhook.Admission{Handler: &RecordCreator{}})
		mgr.GetWebhookServer().Register("/validate-user", &webhook.Admission{Handler: &UniqueEmail{Reader: mgr.GetAPIReader()}})
	}
	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	lg.Info("starting hyve-controller", "webhook", !o.NoWebhook)
	return mgr.Start(ctx)
}
