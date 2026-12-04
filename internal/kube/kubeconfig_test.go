package kube

import (
	"errors"
	"strings"
	"testing"
)

const inlineBase = `apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://example.com:6443
%s
users:
- name: u
  user:
%s
contexts:
- name: x
  context: {cluster: c, user: u}
current-context: x
`

func kubeconfig(cluster, user string) []byte {
	return []byte(strings.Replace(strings.Replace(inlineBase, "%s", cluster, 1), "%s", user, 1))
}

func TestInlineRESTConfig(t *testing.T) {
	cfg, err := InlineRESTConfig(kubeconfig("    insecure-skip-tls-verify: true", "    token: abc"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "https://example.com:6443" || cfg.BearerToken != "abc" {
		t.Fatalf("got %s %q", cfg.Host, cfg.BearerToken)
	}

	for name, kc := range map[string][]byte{
		"token file":  kubeconfig("", "    tokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token"),
		"exec":        kubeconfig("", "    exec: {apiVersion: client.authentication.k8s.io/v1, command: sh}"),
		"cert file":   kubeconfig("", "    client-certificate: /etc/cert\n    client-key: /etc/key"),
		"ca file":     kubeconfig("    certificate-authority: /var/run/secrets/kubernetes.io/serviceaccount/ca.crt", "    token: abc"),
		"auth plugin": kubeconfig("", "    auth-provider: {name: oidc}"),
	} {
		if _, err := InlineRESTConfig(kc); !errors.Is(err, ErrNotInline) {
			t.Errorf("%s: got %v, want ErrNotInline", name, err)
		}
	}
}
