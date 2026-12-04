package install

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/cbridges1/hyve/internal/kube"
)

func pod(name, image, reason, msg string) *unstructured.Unstructured {
	return crashingPod(name, image, reason, msg, 0)
}

func crashingPod(name, image, reason, msg string, restarts int64) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": "hyve-system", "labels": map[string]any{"app": "hyve"}},
		"spec":     map[string]any{"containers": []any{map[string]any{"name": "c", "image": image}}},
		"status": map[string]any{"containerStatuses": []any{map[string]any{
			"name": "c", "image": "docker.io/library/" + image, "restartCount": restarts,
			"state": map[string]any{"waiting": map[string]any{"reason": reason, "message": msg}},
		}}},
	}}
}

func deployment(image string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"selector": map[string]any{"matchLabels": map[string]any{"app": "hyve"}},
			"template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{"name": "c", "image": image}}}},
		},
	}}
}

func TestPodFailure(t *testing.T) {
	notFound := "failed to resolve reference: not found"
	for _, tc := range []struct {
		name   string
		pods   []runtime.Object
		image  string
		wantOK bool
	}{
		{"missing image", []runtime.Object{pod("a", "hyve:x", "ImagePullBackOff", notFound)}, "hyve:x", false},
		{"older rollout's pod", []runtime.Object{pod("a", "hyve:old", "ImagePullBackOff", notFound)}, "hyve:new", true},
		{"transient error", []runtime.Object{pod("a", "hyve:x", "ErrImagePull", "i/o timeout")}, "hyve:x", true},
		{"still creating", []runtime.Object{pod("a", "hyve:x", "ContainerCreating", "")}, "hyve:x", true},
		{"crash looping", []runtime.Object{crashingPod("a", "hyve:x", "CrashLoopBackOff", "back-off", crashRestarts)}, "hyve:x", false},
		{"first crashes", []runtime.Object{crashingPod("a", "hyve:x", "CrashLoopBackOff", "back-off", 1)}, "hyve:x", true},
		{"older rollout crashing", []runtime.Object{crashingPod("a", "hyve:old", "CrashLoopBackOff", "back-off", 9)}, "hyve:new", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kc := &kube.Client{Dynamic: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), tc.pods...), Core: fake.NewClientset()}
			err := podFailure(context.Background(), kc, "hyve-system", deployment(tc.image))
			if (err == nil) != tc.wantOK {
				t.Fatalf("podFailure = %v, want ok=%v", err, tc.wantOK)
			}
			if err != nil && !strings.Contains(err.Error(), tc.image) {
				t.Errorf("error doesn't name the image: %v", err)
			}
			// The fake clientset's logs are "fake logs".
			if err != nil && strings.Contains(err.Error(), "crashing") && !strings.Contains(err.Error(), "fake logs") {
				t.Errorf("a crash doesn't show the log: %v", err)
			}
		})
	}
}

func TestDevBuildNeedsAnImage(t *testing.T) {
	defer func(v string) { Version = v }(Version)
	Version = "dev"
	if _, err := Install(context.Background(), nil, Options{}); err != ErrNoImage {
		t.Fatalf("Install = %v, want ErrNoImage", err)
	}
}

func TestRolledOut(t *testing.T) {
	d := func(gen, observed, replicas, updated, total, available int64) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"generation": gen},
			"spec":     map[string]any{"replicas": replicas},
			"status": map[string]any{"observedGeneration": observed, "updatedReplicas": updated,
				"replicas": total, "availableReplicas": available},
		}}
	}
	for _, tc := range []struct {
		name string
		d    *unstructured.Unstructured
		want bool
	}{
		{"done", d(2, 2, 1, 1, 1, 1), true},
		{"new spec not seen yet", d(3, 2, 1, 1, 1, 1), false},
		{"old pod available, new one not", d(2, 2, 1, 1, 2, 1), false},
		{"nothing updated", d(2, 2, 1, 0, 1, 1), false},
		{"updated, not available", d(2, 2, 1, 1, 1, 0), false},
		{"no replicas", d(1, 1, 0, 0, 0, 0), false},
	} {
		if got := rolledOut(tc.d); got != tc.want {
			t.Errorf("%s: rolledOut = %v, want %v", tc.name, got, tc.want)
		}
	}
}
