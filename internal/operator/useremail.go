package operator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var userListGVK = schema.GroupVersionKind{Group: "hyve.io", Version: "v1alpha1", Kind: "UserList"}

// UniqueEmail refuses a User whose email address (any case) another User
// already has. An address signs a user in, sends their password resets,
// and links them to single sign-on (internal/signin), and each of those
// needs it to name one user. An update that leaves the address as it was
// is let through, so Users that shared one before this check can still be
// changed until one of them gets another.
type UniqueEmail struct {
	// Reader lists Users from the API server, not a cache: the User that
	// just took an address must count.
	Reader client.Reader
}

// Handle implements admission.Handler.
func (h *UniqueEmail) Handle(ctx context.Context, req admission.Request) admission.Response {
	addr, err := userEmail(req.Object.Raw)
	if err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if addr == "" {
		return admission.Allowed("")
	}
	if req.Operation == admissionv1.Update {
		if was, err := userEmail(req.OldObject.Raw); err == nil && strings.EqualFold(was, addr) {
			return admission.Allowed("")
		}
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(userListGVK)
	if err := h.Reader.List(ctx, list); err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	for _, u := range list.Items {
		if u.GetName() == req.Name {
			continue
		}
		if other, _, _ := unstructured.NestedString(u.Object, "spec", "email"); strings.EqualFold(other, addr) {
			return admission.Denied(fmt.Sprintf("%s is already user %s's email address", addr, u.GetName()))
		}
	}
	return admission.Allowed("")
}

func userEmail(raw []byte) (string, error) {
	var u struct {
		Spec struct {
			Email string `json:"email"`
		} `json:"spec"`
	}
	if len(raw) == 0 {
		return "", nil
	}
	if err := json.Unmarshal(raw, &u); err != nil {
		return "", err
	}
	return strings.TrimSpace(u.Spec.Email), nil
}
