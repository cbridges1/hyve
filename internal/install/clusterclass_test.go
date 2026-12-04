package install

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/cbridges1/hyve/internal/kube"
)

func TestClassURL(t *testing.T) {
	for _, tc := range []struct{ fetch, name, want string }{
		{"https://github.com/o/r/releases/v0.2.0/infrastructure-components.yaml", "civo", "https://github.com/o/r/releases/v0.2.0/clusterclass-civo.yaml"},
		{"http://127.0.0.1:8765/infrastructure-components.yaml", "quick-start", "http://127.0.0.1:8765/clusterclass-quick-start.yaml"},
		{"", "https://example.com/my-class.yaml", "https://example.com/my-class.yaml"},
	} {
		got, err := ClassURL(tc.fetch, tc.name)
		if err != nil || got != tc.want {
			t.Errorf("ClassURL(%q, %q) = %q, %v; want %q", tc.fetch, tc.name, got, err, tc.want)
		}
	}
	if _, err := ClassURL("", "civo"); !errors.Is(err, ErrNoClassSource) {
		t.Errorf("a name without a components URL: %v, want ErrNoClassSource", err)
	}
}

func TestIsClassObject(t *testing.T) {
	for _, tc := range []struct {
		apiVersion, kind string
		want             bool
	}{
		{"cluster.x-k8s.io/v1beta2", "ClusterClass", true},
		{"infrastructure.cluster.x-k8s.io/v1alpha1", "CivoClusterTemplate", true},
		{"controlplane.cluster.x-k8s.io/v1beta2", "KubeadmControlPlaneTemplate", true},
		{"bootstrap.cluster.x-k8s.io/v1beta2", "KubeadmConfigTemplate", true},
		{"cluster.x-k8s.io/v1beta2", "Cluster", false},
		{"infrastructure.cluster.x-k8s.io/v1alpha1", "CivoCluster", false},
		{"hyve.io/v1alpha1", "ClusterTemplate", false},
		{"rbac.authorization.k8s.io/v1", "ClusterRole", false},
	} {
		o := &unstructured.Unstructured{}
		o.SetAPIVersion(tc.apiVersion)
		o.SetKind(tc.kind)
		if got := IsClassObject(o); got != tc.want {
			t.Errorf("IsClassObject(%s %s) = %v, want %v", tc.apiVersion, tc.kind, got, tc.want)
		}
	}
}

// A class file with anything but the class and its templates is refused
// before the cluster is touched (kc is nil), and its variables must have
// values.
func TestAddClusterClassRefuses(t *testing.T) {
	files := map[string]string{
		"/extra.yaml": `apiVersion: cluster.x-k8s.io/v1beta2
kind: ClusterClass
metadata: {name: c}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: everyone-admin}
`,
		"/vars.yaml": `apiVersion: cluster.x-k8s.io/v1beta2
kind: ClusterClass
metadata: {name: ${CLASS_NAME}}
`,
		"/empty.yaml": "",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(f))
	}))
	defer srv.Close()
	for path, want := range map[string]string{
		"/extra.yaml":   "ClusterRoleBinding everyone-admin isn't part of a ClusterClass",
		"/vars.yaml":    "CLASS_NAME",
		"/empty.yaml":   "nothing in it",
		"/missing.yaml": "404",
	} {
		_, err := AddClusterClass(context.Background(), reviewing(true), srv.URL+path, "capi-clusters", nil, time.Second)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error containing %q", path, err, want)
		}
	}
}

// A server error is retried; a 404 isn't.
func TestFetchManifestRetries(t *testing.T) {
	saved := fetchRetries
	fetchRetries = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	defer func() { fetchRetries = saved }()
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits[r.URL.Path]++
		switch {
		case r.URL.Path == "/flaky.yaml" && hits[r.URL.Path] < 3:
			w.WriteHeader(http.StatusGatewayTimeout)
		case r.URL.Path == "/flaky.yaml":
			_, _ = w.Write([]byte("ok"))
		case r.URL.Path == "/down.yaml":
			w.WriteHeader(http.StatusBadGateway)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	raw, err := fetchManifest(context.Background(), srv.URL+"/flaky.yaml")
	if err != nil || string(raw) != "ok" || hits["/flaky.yaml"] != 3 {
		t.Errorf("flaky: %q, %v after %d tries; want ok after 3", raw, err, hits["/flaky.yaml"])
	}
	if _, err := fetchManifest(context.Background(), srv.URL+"/down.yaml"); err == nil || hits["/down.yaml"] != 4 {
		t.Errorf("down: %v after %d tries; want an error after 4", err, hits["/down.yaml"])
	}
	if _, err := fetchManifest(context.Background(), srv.URL+"/gone.yaml"); err == nil || hits["/gone.yaml"] != 1 {
		t.Errorf("404: %v after %d tries; want an error after 1", err, hits["/gone.yaml"])
	}
}

// reviewing is a client whose SelfSubjectAccessReviews answer allowed.
func reviewing(allowed bool) *kube.Client {
	cs := kubefake.NewClientset()
	cs.PrependReactor("create", "selfsubjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		r := a.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		r.Status.Allowed = allowed
		return true, r, nil
	})
	return &kube.Client{Core: cs}
}

// Someone who can't create ClusterClasses there gets nothing fetched.
func TestAddClusterClassChecksFirst(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	_, err := AddClusterClass(context.Background(), reviewing(false), srv.URL+"/c.yaml", "capi-clusters", nil, time.Second)
	if !apierrors.IsForbidden(err) || hits != 0 {
		t.Fatalf("got %v after %d fetches, want Forbidden and none", err, hits)
	}
}

// For the host's users, fetches are https only, to public addresses.
func TestPublicOnlyFetch(t *testing.T) {
	hits := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()
	ctx := PublicOnly(context.Background())
	if _, err := fetchManifest(ctx, "http://example.com/c.yaml"); err == nil || !strings.Contains(err.Error(), "https") {
		t.Errorf("http: %v, want refused", err)
	}
	if _, err := fetchManifest(ctx, srv.URL+"/c.yaml"); !errors.Is(err, errNotPublic) || hits != 0 {
		t.Errorf("loopback: %v after %d hits, want errNotPublic", err, hits)
	}
	for _, a := range []string{"10.0.0.1:443", "169.254.169.254:443", "[::1]:443", "100.64.1.1:443", "[::ffff:192.168.1.1]:443"} {
		if err := publicDial("tcp", a, nil); !errors.Is(err, errNotPublic) {
			t.Errorf("%s: %v, want refused", a, err)
		}
	}
	if err := publicDial("tcp", "140.82.112.3:443", nil); err != nil {
		t.Errorf("a public address: %v", err)
	}
}
