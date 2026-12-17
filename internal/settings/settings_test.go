package settings

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestLayers(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithObjects(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: InstallConfigMap},
		Data:       map[string]string{"agentImage": "agent:2", "lazyProviders": "false", "unknown": "x"},
	}).Build()
	fallback := Values{AgentImage: "agent:1", PublicURL: "https://a.example.com"}

	snap, err := Load(ctx, c, "ns", fallback)
	require.NoError(t, err)
	assert.Equal(t, Values{AgentImage: "agent:2", LazyProviders: "false"}, snap.Install)
	v, src := snap.Get(PublicURL)
	assert.Equal(t, "https://a.example.com", v)
	assert.Equal(t, FromDefault, src)

	require.NoError(t, Save(ctx, c, "ns", Values{LazyProviders: "true", AgentImage: "agent:3"}, nil))
	require.NoError(t, Save(ctx, c, "ns", nil, []Key{AgentImage}))
	snap, err = Load(ctx, c, "ns", fallback)
	require.NoError(t, err)
	assert.True(t, snap.Bool(LazyProviders))
	assert.Equal(t, "agent:2", snap.String(AgentImage))
	assert.Equal(t, Values{PublicURL: "https://a.example.com", AgentImage: "agent:2", FleetCopyDownstream: "", LazyProviders: "true"}, snap.Controller())
}

func TestWatchController(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()
	snap, err := Load(ctx, c, "ns", nil)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- WatchController(ctx, c, "ns", nil, snap.Controller(), 10*time.Millisecond) }()
	// Not the controller's: no restart.
	require.NoError(t, Save(ctx, c, "ns", Values{SessionTTL: "1h"}, nil))
	select {
	case err := <-done:
		t.Fatalf("returned %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	require.NoError(t, Save(ctx, c, "ns", Values{AgentImage: "agent:9"}, nil))
	select {
	case err := <-done:
		assert.ErrorIs(t, err, ErrChanged)
	case <-time.After(time.Second):
		t.Fatal("didn't see the change")
	}
}

func TestValidate(t *testing.T) {
	for _, c := range []struct {
		k      Key
		in     string
		out    string
		hasErr bool
	}{
		{SessionTTL, " 96h ", "96h", false},
		{SessionTTL, "4m", "", true},
		{AuditLog, "TRUE", "true", false},
		{AuditLog, "yes", "", true},
		{ShellImage, "", "", false},
		{ShellImage, "a b", "", true},
		{TrustedProxies, "10.0.0.0/8, ,192.0.2.1", "10.0.0.0/8,192.0.2.1", false},
		{PublicURL, "https://h.example.com/", "https://h.example.com", false},
		{PublicURL, "ftp://h.example.com", "", true},
		{PublicURL, "", "", true},
	} {
		got, err := Validate(c.k, c.in)
		if c.hasErr {
			assert.Error(t, err, "%s=%q", c.k, c.in)
			continue
		}
		require.NoError(t, err, "%s=%q", c.k, c.in)
		assert.Equal(t, c.out, got)
	}
}
