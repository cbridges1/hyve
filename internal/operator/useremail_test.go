package operator

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func userObj(name, email string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "hyve.io/v1alpha1", "kind": "User",
		"metadata": map[string]any{"name": name},
		"spec":     map[string]any{},
	}}
	if email != "" {
		_ = unstructured.SetNestedField(u.Object, email, "spec", "email")
	}
	return u
}

func userRequest(t *testing.T, op admissionv1.Operation, now, was *unstructured.Unstructured) admission.Request {
	t.Helper()
	raw := func(u *unstructured.Unstructured) runtime.RawExtension {
		if u == nil {
			return runtime.RawExtension{}
		}
		b, err := json.Marshal(u.Object)
		if err != nil {
			t.Fatal(err)
		}
		return runtime.RawExtension{Raw: b}
	}
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: op, Name: now.GetName(), Object: raw(now), OldObject: raw(was),
	}}
}

func TestUniqueEmail(t *testing.T) {
	ctx := context.Background()
	cl := fake.NewClientBuilder().WithObjects(
		userObj("cedric", "cedric@example.com"),
		userObj("ci", ""),
		// Two that shared an address before the check.
		userObj("old-a", "shared@example.com"),
		userObj("old-b", "Shared@example.com"),
	).Build()
	h := &UniqueEmail{Reader: client.Reader(cl)}

	for _, tc := range []struct {
		name    string
		op      admissionv1.Operation
		now     *unstructured.Unstructured
		was     *unstructured.Unstructured
		allowed bool
	}{
		{"new user, another's address in another case", admissionv1.Create, userObj("cb", "CEDRIC@example.com"), nil, false},
		{"new user, a free address", admissionv1.Create, userObj("dana", "dana@example.com"), nil, true},
		{"new user, no address", admissionv1.Create, userObj("bot", ""), nil, true},
		{"taking another's address", admissionv1.Update, userObj("ci", "cedric@example.com"), userObj("ci", ""), false},
		{"its own address, re-cased", admissionv1.Update, userObj("cedric", "Cedric@Example.com"), userObj("cedric", "cedric@example.com"), true},
		{"an old duplicate, address unchanged", admissionv1.Update, userObj("old-a", "shared@example.com"), userObj("old-a", "shared@example.com"), true},
		{"an old duplicate moving off it", admissionv1.Update, userObj("old-b", "b@example.com"), userObj("old-b", "Shared@example.com"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := h.Handle(ctx, userRequest(t, tc.op, tc.now, tc.was))
			if resp.Allowed != tc.allowed {
				t.Fatalf("allowed = %v, want %v (%v)", resp.Allowed, tc.allowed, resp.Result)
			}
			if !tc.allowed && !strings.Contains(resp.Result.Message, "cedric") {
				t.Errorf("message %q doesn't name the user with the address", resp.Result.Message)
			}
		})
	}
}
