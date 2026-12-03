package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/yaml"

	"github.com/cbridges1/hyve/internal/clusters"
	"github.com/cbridges1/hyve/internal/delivery"
	"github.com/cbridges1/hyve/internal/install"
	"github.com/cbridges1/hyve/internal/kube"
	"github.com/cbridges1/hyve/internal/login"
	"github.com/cbridges1/hyve/internal/templates"
)

// ClusterCmd is `hyve cluster`.
func ClusterCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "cluster",
		Aliases: []string{"clusters"},
		Short:   "Create, inspect, reach, scale and delete clusters",
	}
	AddGlobalFlags(cmd)
	addEnvFlag(cmd)
	addTemplateNSFlag(cmd)
	cmd.AddCommand(clusterCreateCmd(), clusterImportCmd(), clusterAdoptCmd(), clusterListCmd(), clusterShowCmd(), clusterDeleteCmd(), clusterReleaseCmd(),
		clusterKubeconfigCmd(), clusterAuthCmd(), clusterExpireCmd(), clusterScaleCmd(), clusterSetCmd(), clusterUpgradeCmd(), clusterDeploymentsCmd(), clusterResourceCmd())
	return cmd
}

func (s *session) getCluster(ctx context.Context, name string) (*unstructured.Unstructured, error) {
	if isLocal(name) {
		return nil, errLocal()
	}
	c, err := s.kube.Dynamic.Resource(clusters.ClusterGVR).Namespace(s.env()).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) && !strings.Contains(err.Error(), "could not find the requested resource") {
		return nil, fmt.Errorf("cluster %q not found in environment %q", name, s.env())
	}
	return c, err
}

func (s *session) getClass(ctx context.Context, ns, name string) (*unstructured.Unstructured, error) {
	class, err := s.kube.Dynamic.Resource(clusters.ClusterClassGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("ClusterClass %q not found in namespace %q", name, ns)
	}
	return class, err
}

func clusterCreateCmd() *cobra.Command {
	var (
		template, class, classNS, version string
		workerClass, workerType           string
		workers, controlPlane             int64
		ttl                               time.Duration
		noExpiry, noWait, dryRun          bool
		secretsEnv                        bool
		sets, labels                      []string
		timeout                           time.Duration
	)
	cmd := &cobra.Command{
		Use:   "create NAME (--template TEMPLATE | --class CLASS)",
		Short: "Create a cluster from a ClusterTemplate or a ClusterClass",
		Long: `Creates a Cluster API Cluster in the environment. With --template it's
labelled with the template, and filled in from it and its ClusterClass:
the same thing hyve-controller does for a labelled Cluster created any
other way (kubectl, GitOps, the UI). What's deployed to the template (its
group in Fleet) then reaches it.

--set sets ClusterClass variables; values are parsed as JSON when they are
valid JSON (numbers, lists, objects), otherwise used as strings. A variable
the template locks can't be changed.

NAME is lowercased (Kubernetes names are lowercase: letters, digits and
dashes).

By default waits until the cluster is ACTIVE and registered with Fleet.`,
		Example: `  hyve cluster create demo --template capd-small --ttl 4h
  hyve cluster create web --template civo --set region=LON1 --workers 3 -e prod
  hyve cluster create demo --class capd --class-namespace capi-clusters`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if (class == "") == (template == "") {
				return errors.New("give exactly one of --template or --class")
			}
			name, err := clusterName(args[0])
			if err != nil {
				return err
			}
			s, err := newSession()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			c := clusters.New(name, s.env())
			if version != "" {
				_ = unstructured.SetNestedField(c.Object, version, "spec", "topology", "version")
			}
			if cmd.Flags().Changed("control-plane") {
				_ = unstructured.SetNestedField(c.Object, controlPlane, "spec", "topology", "controlPlane", "replicas")
			}
			set, err := parseKV(sets, true)
			if err != nil {
				return err
			}
			if err := clusters.SetVariables(c, set); err != nil {
				return err
			}
			lbl, err := parseLabels(labels)
			if err != nil {
				return err
			}
			if len(lbl) > 0 {
				c.SetLabels(lbl)
			}
			switch {
			case noExpiry:
				c.SetAnnotations(map[string]string{templates.AnnotationExpiresAt: templates.Never})
			case ttl > 0:
				c.SetAnnotations(map[string]string{templates.AnnotationExpiresAt: time.Now().Add(ttl).UTC().Format(time.RFC3339)})
			}

			var t *templates.Template
			var cls *unstructured.Unstructured
			if template != "" {
				if t, err = s.getTemplate(ctx, template); err != nil {
					return err
				}
				if cls, err = s.getClass(ctx, t.ClassNamespace(), t.Spec.ClusterClassRef.Name); err != nil {
					return err
				}
				templates.Label(c, t)
			} else {
				if classNS == "" {
					classNS = s.env()
				}
				if cls, err = s.getClass(ctx, classNS, class); err != nil {
					return err
				}
				_ = unstructured.SetNestedField(c.Object, class, "spec", "topology", "classRef", "name")
				if classNS != c.GetNamespace() {
					_ = unstructured.SetNestedField(c.Object, classNS, "spec", "topology", "classRef", "namespace")
				}
			}
			// Local mode adds providers when first needed: this class's.
			added, _, err := install.EnsureProviders(ctx, s.kube, install.RefKinds(cls), install.LeanOptions{Log: logf})
			if err != nil {
				return err
			}
			for _, p := range added {
				logf("Added Cluster API provider %s, which ClusterClass %s needs", p, cls.GetName())
			}
			if cmd.Flags().Changed("workers") || workerClass != "" || workerType != "" {
				typ, wc := clusters.DefaultWorkers(cls)
				count := int64(1)
				if t != nil && t.Spec.Workers != nil {
					if t.Spec.Workers.Type != "" {
						typ, wc = t.Spec.Workers.Type, clusters.FirstWorkerClass(cls, t.Spec.Workers.Type)
					}
					if t.Spec.Workers.Class != "" {
						wc = t.Spec.Workers.Class
					}
					if t.Spec.Workers.Count != nil {
						count = *t.Spec.Workers.Count
					}
				}
				if workerType != "" {
					typ, wc = workerType, clusters.FirstWorkerClass(cls, workerType)
				}
				if workerClass != "" {
					wc = workerClass
				}
				if cmd.Flags().Changed("workers") {
					count = workers
				}
				if wc == "" {
					return fmt.Errorf("ClusterClass %s has no %s workers", cls.GetName(), typ)
				}
				if err := clusters.SetWorkers(c, typ, wc, count); err != nil {
					return err
				}
			}
			// The controller's webhook does this too when the Cluster is
			// created; doing it here shows what's coming and catches
			// mistakes before anything is sent.
			if t != nil {
				err = templates.Fill(c, t, cls, time.Now())
			} else {
				err = clusters.FillDefaults(c, cls)
			}
			if err != nil {
				return err
			}
			if secretsEnv && t != nil {
				if err := secretsFromEnv(ctx, s, t); err != nil {
					return err
				}
			}
			if dryRun {
				out, err := yaml.Marshal(c.Object)
				if err != nil {
					return err
				}
				_, err = os.Stdout.Write(out)
				return err
			}
			if _, err := s.kube.Dynamic.Resource(clusters.ClusterGVR).Namespace(c.GetNamespace()).Create(ctx, c, metav1.CreateOptions{FieldManager: kube.FieldManager}); err != nil {
				return err
			}
			logf("Created cluster %s in environment %s", c.GetName(), c.GetNamespace())
			if exp := c.GetAnnotations()[templates.AnnotationExpiresAt]; exp != "" && exp != templates.Never {
				logf("It expires at %s", exp)
			}
			if noWait {
				return nil
			}
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			if err := waitReady(ctx, s, c.GetNamespace(), c.GetName(), timeout); err != nil {
				return err
			}
			logf("Cluster %s is ready. 'hyve cluster auth %s' points kubectl at it.", c.GetName(), c.GetName())
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVarP(&template, "template", "t", "", "ClusterTemplate to build from (in the template namespace)")
	f.StringVar(&class, "class", "", "ClusterClass to build from, without a template")
	f.StringVar(&classNS, "class-namespace", "", "the ClusterClass's namespace with --class (default: the environment)")
	f.DurationVar(&ttl, "ttl", 0, "expire the cluster this long after creation (replaces the template's schedule)")
	f.BoolVar(&noExpiry, "no-expiry", false, "don't expire the cluster, whatever the template's schedule")
	f.StringVar(&version, "version", "", "Kubernetes version (default: the template's, or the class's hyve.io/default-version)")
	f.Int64Var(&controlPlane, "control-plane", 0, "control-plane replicas (default: 1 for a machine-based control plane, none for a managed one)")
	f.Int64Var(&workers, "workers", 1, "worker replicas")
	f.StringVar(&workerClass, "worker-class", "", "worker class (default: the template's, or the class's first)")
	f.StringVar(&workerType, "worker-type", "", "machineDeployment or machinePool")
	f.StringArrayVar(&sets, "set", nil, "ClusterClass variable name=value (repeatable)")
	f.StringArrayVar(&labels, "label", nil, "label key=value on the Cluster (repeatable; Fleet sees it through CAAPF)")
	f.BoolVar(&noWait, "no-wait", false, "return once the Cluster object is created")
	f.BoolVar(&dryRun, "dry-run", false, "print the Cluster instead of creating it")
	f.BoolVar(&secretsEnv, "secrets-env", false, "create the Secrets the Deployments aimed at the template copy, from environment variables: Secret my-secret from MY_SECRET (a JSON object of keys, or one value under key \"value\")")
	f.DurationVar(&timeout, "timeout", 30*time.Minute, "how long to wait")
	return cmd
}

// waitReady waits until the cluster is ACTIVE and, when Fleet is
// installed, CAAPF has registered it and its Fleet agent is ready.
func waitReady(ctx context.Context, s *session, ns, name string, timeout time.Duration) error {
	fleet := s.kube.HasKind("fleet.cattle.io", "v1alpha1", "Cluster")
	return kube.Poll(ctx, 10*time.Second, timeout, func(m string) { logf("  %s", m) }, func(ctx context.Context) (bool, string, error) {
		c, err := s.kube.Dynamic.Resource(clusters.ClusterGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return false, "", err
		}
		phase := clusters.Phase(c)
		if phase == "FAILED" || phase == "DELETING" {
			return false, "", fmt.Errorf("cluster is %s", phase)
		}
		if phase != "ACTIVE" {
			return false, "provisioning: " + phase, nil
		}
		if !fleet {
			return true, "", nil
		}
		fc, err := clusters.FleetCluster(ctx, s.kube.Dynamic, ns, name)
		if err != nil {
			return false, "", err
		}
		if fc == nil {
			return false, "waiting for CAAPF to register it with Fleet", nil
		}
		if !clusters.FleetReady(fc) {
			return false, "waiting for its Fleet agent", nil
		}
		return true, "", nil
	})
}

func clusterKubeconfigCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "kubeconfig NAME",
		Short: "Print a kubeconfig that reaches a cluster through the proxy, as you",
		Long: `Prints a kubeconfig for <url>/k8s/clusters/<id> on the signed-in server:
the same proxy and the same sign-in as the management cluster, so kubectl
runs under your own permissions. It holds no secret; it runs 'hyve token'.
The cluster's admin credentials are never handed out. 'hyve cluster auth'
adds it to your kubeconfig instead. NAME local is the host cluster.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out, err := clusterKubeconfig(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			_, err = os.Stdout.Write(out)
			return err
		},
	}
}

func clusterAuthCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "auth NAME",
		Short: "Add a cluster to your kubeconfig and switch kubectl to it",
		Long: `Adds the kubeconfig 'hyve cluster kubeconfig' prints to your kubeconfig
($KUBECONFIG, or ~/.kube/config) and makes it the current context, so
kubectl reaches the cluster through the signed-in server's proxy, as you.
Running it again refreshes the entry. Like that kubeconfig, it holds no
secret: the credential is 'hyve token'. NAME local is the host cluster.`,
		Example: `  hyve cluster auth demo
  hyve cluster auth local
  hyve cluster auth web -e prod`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			out, err := clusterKubeconfig(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			add, err := clientcmd.Load(out)
			if err != nil {
				return err
			}
			po := clientcmd.NewDefaultPathOptions()
			cfg, err := po.GetStartingConfig()
			if err != nil {
				return err
			}
			for k, v := range add.Clusters {
				cfg.Clusters[k] = v
			}
			for k, v := range add.AuthInfos {
				cfg.AuthInfos[k] = v
			}
			for k, v := range add.Contexts {
				cfg.Contexts[k] = v
			}
			cfg.CurrentContext = add.CurrentContext
			if err := clientcmd.ModifyConfig(po, *cfg, true); err != nil {
				return err
			}
			logf("Switched kubectl to context %s (in %s)", add.CurrentContext, po.GetDefaultFilename())
			return nil
		},
	}
}

// clusterKubeconfig is the kubeconfig for a cluster through the signed-in
// server's proxy.
func clusterKubeconfig(ctx context.Context, name string) ([]byte, error) {
	s, err := newSession()
	if err != nil {
		return nil, err
	}
	if s.server == nil {
		return nil, errors.New("needs a signed-in server ('hyve login'), not --kubeconfig")
	}
	// The host serves child clusters through the agent's tunnel, or its
	// direct path (docs: how-it-works); a
	// cluster's ID is <environment>.<name>, and the host's own is local.
	id := login.LocalCluster
	if !isLocal(name) {
		c, err := s.getCluster(ctx, name)
		if err != nil {
			return nil, err
		}
		id = c.GetNamespace() + "." + c.GetName()
	}
	bin, err := os.Executable()
	if err != nil {
		return nil, errors.New("can't find the hyve binary's path for the exec credential")
	}
	return login.Kubeconfig(s.server, id, bin, ExplicitHome())
}

func clusterListCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List clusters",
		Long: `Lists the environment's clusters, after the host cluster, local, which
is in no environment.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := newSession()
			if err != nil {
				return err
			}
			ns := s.env()
			if all {
				ns = ""
			}
			list, err := s.kube.Dynamic.Resource(clusters.ClusterGVR).Namespace(ns).List(cmd.Context(), metav1.ListOptions{})
			if err != nil {
				return err
			}
			sort.Slice(list.Items, func(i, j int) bool {
				a, b := list.Items[i], list.Items[j]
				return a.GetNamespace()+"/"+a.GetName() < b.GetNamespace()+"/"+b.GetName()
			})
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
			head := "NAME\tTEMPLATE\tCLASS\tVERSION\tPHASE\tEXPIRES\tAGE"
			if all {
				head = "ENVIRONMENT\t" + head
			}
			_, _ = fmt.Fprintln(w, head)
			importedVersions := s.importedVersions(cmd.Context(), ns)
			// The host first, whatever the environment: it's in none.
			l := s.localSummary(cmd.Context())
			row := fmt.Sprintf("%s\t-\t-\t%s\thost\t-\t%s", login.LocalCluster, l.version, l.age)
			if all {
				row = "-\t" + row
			}
			_, _ = fmt.Fprintln(w, row)
			for i := range list.Items {
				c := &list.Items[i]
				class, _, _ := unstructured.NestedString(c.Object, "spec", "topology", "classRef", "name")
				version, _, _ := unstructured.NestedString(c.Object, "spec", "topology", "version")
				if clusters.Origin(c) == clusters.OriginImported {
					class, version = "(imported)", importedVersions[c.GetNamespace()+"/"+c.GetName()]
				}
				tn, _ := templates.Ref(c)
				row := fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%s", c.GetName(), dash(tn), dash(class), dash(version), clusters.Phase(c), expiresAt(c), clusters.Age(c.GetCreationTimestamp().Time))
				if all {
					row = c.GetNamespace() + "\t" + row
				}
				_, _ = fmt.Fprintln(w, row)
			}
			return w.Flush()
		},
	}
	cmd.Flags().BoolVarP(&all, "all-environments", "A", false, "list clusters in every environment")
	return cmd
}

// importedVersions are the Kubernetes versions imported clusters report,
// by namespace/name.
func (s *session) importedVersions(ctx context.Context, ns string) map[string]string {
	out := map[string]string{}
	list, err := s.kube.Dynamic.Resource(clusters.ImportedControlPlaneGVR).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return out
	}
	for _, cp := range list.Items {
		v, _, _ := unstructured.NestedString(cp.Object, "status", "version")
		out[cp.GetNamespace()+"/"+cp.GetName()] = v
	}
	return out
}

func expiresAt(c *unstructured.Unstructured) string {
	return dash(c.GetAnnotations()[templates.AnnotationExpiresAt])
}

func clusterShowCmd() *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "show NAME",
		Short: "Show a cluster's spec, Fleet state and conditions",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newSession()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if isLocal(args[0]) && output == "" {
				s.showLocal(ctx)
				return nil
			}
			c, err := s.getCluster(ctx, args[0])
			if err != nil {
				return err
			}
			if err := checkOutput(output); err != nil {
				return err
			}
			if output != "" {
				return printObjects(output, tidy(c))
			}
			topo := func(f ...string) string {
				v, _, _ := unstructured.NestedFieldNoCopy(c.Object, append([]string{"spec", "topology"}, f...)...)
				if v == nil {
					return "-"
				}
				return fmt.Sprint(v)
			}
			tn, tns := templates.Ref(c)
			if tn != "" {
				tn = tns + "/" + tn
			}
			classNS := topo("classRef", "namespace")
			if classNS == "-" {
				classNS = c.GetNamespace()
			}
			fmt.Printf("Name:          %s\n", c.GetName())
			fmt.Printf("Environment:   %s\n", c.GetNamespace())
			fmt.Printf("Template:      %s\n", dash(tn))
			if clusters.Origin(c) == clusters.OriginImported {
				fmt.Printf("Origin:        imported (hyve doesn't manage its lifecycle; deleting detaches it)\n")
				if cp, err := s.kube.Dynamic.Resource(clusters.ImportedControlPlaneGVR).Namespace(c.GetNamespace()).Get(ctx, c.GetName(), metav1.GetOptions{}); err == nil {
					host, _, _ := unstructured.NestedString(cp.Object, "spec", "controlPlaneEndpoint", "host")
					port, _, _ := unstructured.NestedInt64(cp.Object, "spec", "controlPlaneEndpoint", "port")
					v, _, _ := unstructured.NestedString(cp.Object, "status", "version")
					fmt.Printf("API server:    %s:%d\n", host, port)
					fmt.Printf("Version:       %s\n", dash(v))
					for _, l := range clusters.Conditions(cp) {
						fmt.Printf("Reachable:     %s\n", l)
					}
				}
				fmt.Printf("Phase:         %s\n", clusters.Phase(c))
				fmt.Println("Conditions:")
				for _, l := range clusters.Conditions(c) {
					fmt.Println("  " + l)
				}
				return nil
			}
			if clusters.Origin(c) == clusters.OriginAdopted {
				fmt.Printf("Origin:        adopted\n")
			}
			fmt.Printf("Class:         %s/%s\n", classNS, topo("classRef", "name"))
			fmt.Printf("Expires:       %s\n", expiresAt(c))
			fmt.Printf("Version:       %s\n", topo("version"))
			fmt.Printf("Control plane: %s\n", topo("controlPlane", "replicas"))
			for _, typ := range []string{clusters.MachineDeployment, clusters.MachinePool} {
				ws, _, _ := unstructured.NestedSlice(c.Object, "spec", "topology", "workers", typ+"s")
				for _, w := range ws {
					if m, ok := w.(map[string]any); ok {
						fmt.Printf("Workers:       %v × %v (%v)\n", m["replicas"], m["class"], m["name"])
					}
				}
			}
			vars := clusters.Variables(c)
			names := make([]string, 0, len(vars))
			for n := range vars {
				names = append(names, n)
			}
			sort.Strings(names)
			for _, n := range names {
				val, _ := json.Marshal(vars[n])
				fmt.Printf("Variable:      %s=%s\n", n, val)
			}
			fmt.Printf("Phase:         %s\n", clusters.Phase(c))
			if fc, err := clusters.FleetCluster(ctx, s.kube.Dynamic, c.GetNamespace(), c.GetName()); err == nil {
				switch {
				case fc == nil:
					fmt.Println("Fleet:         not registered")
				case clusters.FleetReady(fc):
					fmt.Println("Fleet:         agent ready")
				default:
					fmt.Println("Fleet:         agent not ready")
				}
			}
			var keys []string
			for k := range c.GetLabels() {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Printf("Label:         %s=%s\n", k, c.GetLabels()[k])
			}
			fmt.Println("Conditions:")
			for _, l := range clusters.Conditions(c) {
				fmt.Println("  " + l)
			}
			return nil
		},
	}
	addOutputFlag(cmd, &output)
	return cmd
}

func clusterDeleteCmd() *cobra.Command {
	var wait, yes bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "delete NAME",
		Short: "Delete a cluster and what Fleet deployed for it",
		Long: `Deletes a cluster: its provider deletes the cluster itself (unless its
template retains it), and Fleet what it deployed for it. An imported
cluster is detached instead, and keeps running. To stop managing a
cluster hyve made or adopted and keep it running, use 'hyve cluster
release'.

Asks you to type the cluster's name; --yes doesn't (scripts).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := newSession()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			ns, name := s.env(), args[0]
			if isLocal(name) {
				return errLocal()
			}
			ri := s.kube.Dynamic.Resource(clusters.ClusterGVR).Namespace(ns)
			c, err := s.getCluster(ctx, name)
			if err != nil {
				return err
			}
			what := "delete it and the cluster itself"
			if clusters.Origin(c) == clusters.OriginImported {
				what = "detach it (it keeps running)"
			}
			if err := confirmName(cmd, name, what, yes); err != nil {
				return err
			}
			if err := ri.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
				return err
			}
			if clusters.Origin(c) == clusters.OriginImported {
				logf("Detaching imported cluster %s in environment %s (the cluster itself is left running)", name, ns)
			} else {
				logf("Deleting cluster %s in environment %s", name, ns)
			}
			if !wait {
				return nil
			}
			err = kube.Poll(ctx, 5*time.Second, timeout, nil, func(ctx context.Context) (bool, string, error) {
				_, err := ri.Get(ctx, name, metav1.GetOptions{})
				if apierrors.IsNotFound(err) {
					return true, "", nil
				}
				return false, "", err
			})
			if err != nil {
				return err
			}
			logf("Deleted")
			return nil
		},
	}
	cmd.Flags().BoolVar(&wait, "wait", true, "wait until the cluster is gone")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "don't ask to type the cluster's name")
	cmd.Flags().DurationVar(&timeout, "timeout", 15*time.Minute, "how long to wait")
	return cmd
}

func clusterExpireCmd() *cobra.Command {
	var in time.Duration
	var at string
	var never bool
	cmd := &cobra.Command{
		Use:   "expire NAME (--in DURATION | --at TIME | --never)",
		Short: "Set when a cluster expires (hyve-controller deletes it then), or stop it expiring",
		Example: `  hyve cluster expire web --in 8h
  hyve cluster expire web --at 2026-12-01T17:00:00Z
  hyve cluster expire web --never`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			n := 0
			for _, set := range []bool{in != 0, at != "", never} {
				if set {
					n++
				}
			}
			if n != 1 {
				return errors.New("give exactly one of --in, --at or --never")
			}
			value := templates.Never
			if in != 0 {
				value = time.Now().Add(in).UTC().Format(time.RFC3339)
			} else if at != "" {
				t, err := time.Parse(time.RFC3339, at)
				if err != nil {
					return fmt.Errorf("--at: want RFC 3339 (2026-12-01T17:00:00Z): %w", err)
				}
				value = t.UTC().Format(time.RFC3339)
			}
			s, err := newSession()
			if err != nil {
				return err
			}
			if isLocal(args[0]) {
				return errLocal()
			}
			patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{templates.AnnotationExpiresAt: value}}})
			if _, err := s.kube.Dynamic.Resource(clusters.ClusterGVR).Namespace(s.env()).Patch(cmd.Context(), args[0], types.MergePatchType, patch, metav1.PatchOptions{FieldManager: kube.FieldManager}); err != nil {
				return err
			}
			if value == templates.Never {
				logf("Cluster %s no longer expires", args[0])
			} else {
				logf("Cluster %s expires at %s", args[0], value)
			}
			return nil
		},
	}
	cmd.Flags().DurationVar(&in, "in", 0, "expire this long from now")
	cmd.Flags().StringVar(&at, "at", "", "expire at this RFC 3339 time")
	cmd.Flags().BoolVar(&never, "never", false, "never expire, whatever the template's schedule")
	return cmd
}

func clusterScaleCmd() *cobra.Command {
	var workers, controlPlane int64
	cmd := &cobra.Command{
		Use:   "scale NAME (--workers N | --control-plane N)",
		Short: "Change a cluster's worker or control-plane replicas",
		Long: `Sets the replicas of the cluster's worker group, or its control plane's.

A managed cluster whose ClusterClass has no worker groups (Civo's) counts
its nodes with the class's nodeCount variable instead: --workers sets
that, and the provider resizes the node pool. A template that locks
nodeCount keeps its clusters at its own. To change other variables
(a node size, say), use 'hyve cluster set'.`,
		Example: `  hyve cluster scale web --workers 3`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			wc, cc := cmd.Flags().Changed("workers"), cmd.Flags().Changed("control-plane")
			if !wc && !cc {
				return errors.New("give --workers and/or --control-plane")
			}
			s, err := newSession()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			c, err := s.getCluster(ctx, args[0])
			if err != nil {
				return err
			}
			if clusters.Origin(c) == clusters.OriginImported {
				return fmt.Errorf("cluster %s is imported: hyve doesn't scale it", c.GetName())
			}
			if cc {
				if err := unstructured.SetNestedField(c.Object, controlPlane, "spec", "topology", "controlPlane", "replicas"); err != nil {
					return err
				}
			}
			if wc {
				found := false
				for _, typ := range []string{clusters.MachineDeployment, clusters.MachinePool} {
					ws, ok, _ := unstructured.NestedSlice(c.Object, "spec", "topology", "workers", typ+"s")
					if !ok || len(ws) == 0 {
						continue
					}
					if len(ws) > 1 {
						return fmt.Errorf("cluster %s has %d worker groups; scale them with kubectl", c.GetName(), len(ws))
					}
					m := ws[0].(map[string]any)
					m["replicas"] = workers
					if err := unstructured.SetNestedSlice(c.Object, ws, "spec", "topology", "workers", typ+"s"); err != nil {
						return err
					}
					found = true
				}
				if !found {
					// No worker groups: the class's node count, if it has one.
					name, _, _ := unstructured.NestedString(c.Object, "spec", "topology", "classRef", "name")
					ns, _, _ := unstructured.NestedString(c.Object, "spec", "topology", "classRef", "namespace")
					if ns == "" {
						ns = c.GetNamespace()
					}
					cls, err := s.getClass(ctx, ns, name)
					if err != nil {
						return err
					}
					if !clusters.ClassVariable(cls, clusters.NodeCountVariable) {
						return fmt.Errorf("cluster %s has no workers to scale, and ClusterClass %s has no %s variable", c.GetName(), name, clusters.NodeCountVariable)
					}
					vars := clusters.Variables(c)
					vars[clusters.NodeCountVariable] = workers
					if err := clusters.SetVariables(c, vars); err != nil {
						return err
					}
				}
			}
			if _, err := s.kube.Dynamic.Resource(clusters.ClusterGVR).Namespace(c.GetNamespace()).Update(ctx, c, metav1.UpdateOptions{FieldManager: kube.FieldManager}); err != nil {
				return err
			}
			logf("Scaling cluster %s", c.GetName())
			return nil
		},
	}
	cmd.Flags().Int64Var(&workers, "workers", 0, "worker replicas (or nodes, for a class without worker groups)")
	cmd.Flags().Int64Var(&controlPlane, "control-plane", 0, "control-plane replicas")
	return cmd
}

func clusterSetCmd() *cobra.Command {
	var unset []string
	cmd := &cobra.Command{
		Use:   "set NAME [VARIABLE=VALUE...]",
		Short: "Change a cluster's ClusterClass variables",
		Long: `Sets (or, with --unset, removes) variables on a cluster's topology;
Cluster API and the provider then apply them. Values are parsed as JSON
when they are valid JSON (numbers, lists, objects), otherwise used as
strings. A variable the template locks can't be changed.

Whether a change reaches a running cluster is up to its provider: Civo
resizes the node pool for nodeCount, but reads nodeSize only when it
creates the cluster.`,
		Example: `  hyve cluster set web nodeCount=2
  hyve cluster set web --unset firewallID`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			set, err := parseKV(args[1:], true)
			if err != nil {
				return err
			}
			if len(set) == 0 && len(unset) == 0 {
				return errors.New("give VARIABLE=VALUE or --unset VARIABLE")
			}
			s, err := newSession()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			c, err := s.getCluster(ctx, args[0])
			if err != nil {
				return err
			}
			if clusters.Origin(c) == clusters.OriginImported {
				return fmt.Errorf("cluster %s is imported: it has no variables", c.GetName())
			}
			vars := clusters.Variables(c)
			for k, v := range set {
				vars[k] = v
			}
			for _, k := range unset {
				delete(vars, k)
			}
			if err := clusters.SetVariables(c, vars); err != nil {
				return err
			}
			if _, err := s.kube.Dynamic.Resource(clusters.ClusterGVR).Namespace(c.GetNamespace()).Update(ctx, c, metav1.UpdateOptions{FieldManager: kube.FieldManager}); err != nil {
				return err
			}
			logf("Updated cluster %s's variables", c.GetName())
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&unset, "unset", nil, "variable to remove (repeatable)")
	return cmd
}

func clusterUpgradeCmd() *cobra.Command {
	var version string
	cmd := &cobra.Command{
		Use:   "upgrade NAME --version VERSION",
		Short: "Change a cluster's Kubernetes version",
		Long: `Sets the cluster's Kubernetes version (spec.topology.version). Cluster API
rolls the control plane to it, then the workers, one machine at a time.
The ClusterClass's providers must support the version; Cluster API refuses
skipping a minor version or going back. A template that locks
kubernetesVersion keeps its clusters at its own.`,
		Example: `  hyve cluster upgrade demo --version v1.35.2`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if version == "" {
				return errors.New("give --version")
			}
			if !strings.HasPrefix(version, "v") {
				version = "v" + version
			}
			s, err := newSession()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			c, err := s.getCluster(ctx, args[0])
			if err != nil {
				return err
			}
			if clusters.Origin(c) == clusters.OriginImported {
				return fmt.Errorf("cluster %s is imported: hyve doesn't upgrade it", c.GetName())
			}
			cur, _, _ := unstructured.NestedString(c.Object, "spec", "topology", "version")
			if cur == version {
				logf("Cluster %s is already at %s", c.GetName(), version)
				return nil
			}
			if err := unstructured.SetNestedField(c.Object, version, "spec", "topology", "version"); err != nil {
				return err
			}
			if _, err := s.kube.Dynamic.Resource(clusters.ClusterGVR).Namespace(c.GetNamespace()).Update(ctx, c, metav1.UpdateOptions{FieldManager: kube.FieldManager}); err != nil {
				return err
			}
			logf("Upgrading cluster %s from %s to %s; 'hyve cluster show %s' follows it", c.GetName(), cur, version, c.GetName())
			return nil
		},
	}
	cmd.Flags().StringVar(&version, "version", "", "the Kubernetes version, e.g. v1.35.2")
	return cmd
}

// secretsFromEnv creates or updates, in the template's namespace, each
// Secret the Deployments reaching the template's clusters name for which an environment variable
// of the same name (upper case, '-' as '_') is set. Values are never
// printed.
func secretsFromEnv(ctx context.Context, s *session, t *templates.Template) error {
	items, err := delivery.List(ctx, s.kube.Dynamic, t.Namespace, []string{t.Namespace})
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, it := range delivery.ForTemplate(items, t.Name, t.Spec.ClusterClassRef.Name) {
		for _, name := range delivery.Secrets(it.Object) {
			if seen[name] {
				continue
			}
			seen[name] = true
			env := strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
			raw, ok := os.LookupEnv(env)
			if !ok {
				continue
			}
			data := map[string]any{}
			var obj map[string]any
			if err := json.Unmarshal([]byte(raw), &obj); err == nil && len(obj) > 0 {
				for k, v := range obj {
					data[k] = fmt.Sprint(v)
				}
			} else {
				data["value"] = raw
			}
			sec := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": "v1", "kind": "Secret", "type": "Opaque",
				"metadata":   map[string]any{"name": name, "namespace": t.Namespace, "labels": map[string]any{clusters.LabelManagedBy: clusters.ManagedBy}},
				"stringData": data,
			}}
			if err := s.kube.ApplyObject(ctx, sec); err != nil {
				return fmt.Errorf("Secret %s from $%s: %w", name, env, err) //nolint:staticcheck // "Secret" is the Kubernetes kind
			}
			logf("Secret %s/%s set from $%s (%d keys)", t.Namespace, name, env, len(data))
		}
	}
	return nil
}
