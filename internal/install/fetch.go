package install

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/cbridges1/hyve/internal/kube"
)

type publicOnlyKey struct{}

// PublicOnly marks ctx so the manifests fetched with it (AddClusterClass,
// AddProvider) come only over https and only from public addresses. The
// host fetches on behalf of its users, from inside the cluster: without
// this, a URL could reach the cluster's own Services or a cloud's metadata
// endpoint.
func PublicOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, publicOnlyKey{}, true)
}

func publicOnly(ctx context.Context) bool {
	v, _ := ctx.Value(publicOnlyKey{}).(bool)
	return v
}

// errNotPublic is publicDial's refusal.
var errNotPublic = errors.New("not a public address")

// carrierNAT is 100.64.0.0/10, shared address space netip doesn't count as
// private.
var carrierNAT = netip.MustParsePrefix("100.64.0.0/10")

// publicDial refuses connections to loopback, private, link-local and
// other non-public addresses. It runs on the resolved address, so
// redirects and DNS answers are checked too.
func publicDial(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	ip := ap.Addr().Unmap()
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.IsInterfaceLocalMulticast() || carrierNAT.Contains(ip) {
		return fmt.Errorf("%s: %w", ip, errNotPublic)
	}
	return nil
}

var publicClient = &http.Client{
	Timeout: 5 * time.Minute,
	Transport: &http.Transport{
		// No proxy: the dial check has to see the real destination.
		DialContext:         (&net.Dialer{Timeout: 30 * time.Second, Control: publicDial}).DialContext,
		TLSHandshakeTimeout: 15 * time.Second,
		ForceAttemptHTTP2:   true,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return fmt.Errorf("redirected to %s: only https is fetched", req.URL.Redacted())
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

func fetchClient(ctx context.Context) *http.Client {
	if publicOnly(ctx) {
		return publicClient
	}
	return http.DefaultClient
}

// mayCreate checks, before anything is fetched, that kc's user may create
// resource in namespace ("" for cluster-scoped), so a fetch is never made
// for someone who couldn't apply its result.
func mayCreate(ctx context.Context, kc *kube.Client, group, resource, namespace string) error {
	res, err := kc.Core.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authorizationv1.SelfSubjectAccessReview{
		Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authorizationv1.ResourceAttributes{
			Verb: "create", Group: group, Resource: resource, Namespace: namespace,
		}},
	}, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	if !res.Status.Allowed {
		where := "the cluster"
		if namespace != "" {
			where = "namespace " + namespace
		}
		return apierrors.NewForbidden(schema.GroupResource{Group: group, Resource: resource}, "",
			fmt.Errorf("you can't create %s in %s", resource, where))
	}
	return nil
}
