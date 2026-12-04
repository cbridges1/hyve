package kube

import (
	"errors"
	"fmt"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// ErrNotInline is CheckInline's refusal.
var ErrNotInline = errors.New("the kubeconfig must carry its credentials inline")

// CheckInline refuses a kubeconfig that would make the process using it
// read its own files or run a command: exec and auth-provider plugins,
// token files, and certificate, key or CA paths. A kubeconfig that comes
// from the cluster (a <name>-kubeconfig Secret, one a user pasted) is
// written by someone else, so in the host or hyve-controller such a path
// could point at their own ServiceAccount token.
func CheckInline(c *clientcmdapi.Config) error {
	for name, u := range c.AuthInfos {
		switch {
		case u.Exec != nil, u.AuthProvider != nil:
			return fmt.Errorf("%w: user %q signs in by running a command", ErrNotInline, name)
		case u.TokenFile != "", u.ClientCertificate != "", u.ClientKey != "":
			return fmt.Errorf("%w: user %q reads a file", ErrNotInline, name)
		}
	}
	for name, cl := range c.Clusters {
		if cl.CertificateAuthority != "" {
			return fmt.Errorf("%w: cluster %q reads its CA from a file", ErrNotInline, name)
		}
	}
	return nil
}

// InlineRESTConfig is clientcmd.RESTConfigFromKubeConfig for a kubeconfig
// from the cluster: it refuses one CheckInline refuses.
func InlineRESTConfig(kubeconfig []byte) (*rest.Config, error) {
	c, err := clientcmd.Load(kubeconfig)
	if err != nil {
		return nil, err
	}
	if err := CheckInline(c); err != nil {
		return nil, err
	}
	return clientcmd.NewDefaultClientConfig(*c, &clientcmd.ConfigOverrides{}).ClientConfig()
}
