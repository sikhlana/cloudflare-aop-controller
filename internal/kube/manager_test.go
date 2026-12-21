package kube_test

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
)

func params() kube.ManagerParams {
	return kube.ManagerParams{
		RestConfig:     &rest.Config{Host: "https://127.0.0.1:6443"},
		Namespace:      "aop-system",
		CASecret:       kube.CASecretConfig{Name: "cluster-ca"},
		TrustBundle:    kube.TrustBundleConfig{Name: "trusted-siblings", Key: "ca.crt"},
		LeaderElection: kube.LeaderElectionConfig{Enabled: true, ID: "cloudflare-aop-controller"},
		Logger:         slog.New(slog.DiscardHandler),
	}
}

func options(t *testing.T, p kube.ManagerParams) manager.Options {
	t.Helper()

	opts, err := kube.ManagerOptions(p)
	require.NoError(t, err)

	return opts
}

func TestManagerOptionsTurnOffItsServers(t *testing.T) {
	opts := options(t, params())

	assert.Equal(t, "0", opts.Metrics.BindAddress, "the metrics server is pkg's httpserver, not controller-runtime's")
	assert.Equal(t, "0", opts.HealthProbeBindAddress, "the probes are httphealth's, not controller-runtime's")
}

func TestManagerOptionsLeaderElection(t *testing.T) {
	opts := options(t, params())

	assert.True(t, opts.LeaderElection)
	assert.Equal(t, "cloudflare-aop-controller", opts.LeaderElectionID)
	assert.Equal(t, "aop-system", opts.LeaderElectionNamespace, "the lease lives in the controller's namespace")
	assert.True(t, opts.LeaderElectionReleaseOnCancel, "a stopped leader hands the lease over at once")
	assert.Nil(t, opts.LeaseDuration, "zero Settings keep controller-runtime's timings")
	assert.Nil(t, opts.RenewDeadline)
	assert.Nil(t, opts.RetryPeriod)
}

func TestManagerOptionsLeaderElectionOff(t *testing.T) {
	p := params()
	p.LeaderElection = kube.LeaderElectionConfig{}

	assert.False(t, options(t, p).LeaderElection)
}

func TestManagerOptionsSettings(t *testing.T) {
	p := params()
	p.Settings = kube.Settings{LeaseDuration: 2 * time.Second, RenewDeadline: time.Second, RetryPeriod: time.Second / 5}

	opts := options(t, p)

	assert.Equal(t, new(2*time.Second), opts.LeaseDuration)
	assert.Equal(t, new(time.Second), opts.RenewDeadline)
	assert.Equal(t, new(time.Second/5), opts.RetryPeriod)
}

func TestManagerOptionsShutdownAndWarmup(t *testing.T) {
	opts := options(t, params())

	assert.Equal(t, new(kube.GracefulShutdownTimeout), opts.GracefulShutdownTimeout)
	assert.Equal(t, 10*time.Second, kube.GracefulShutdownTimeout, "under kernel's 15s stop timeout")
	assert.Equal(t, new(true), opts.Controller.EnableWarmup, "standbys sync their caches before they lead")
}

func TestManagerOptionsLogThroughTheAppsLogger(t *testing.T) {
	var out bytes.Buffer

	p := params()
	p.Logger = slog.New(slog.NewJSONHandler(&out, nil))

	options(t, p).Logger.Info("from the manager")

	assert.Contains(t, out.String(), `"msg":"from the manager"`)
}

func TestManagerOptionsScopeCacheByName(t *testing.T) {
	tests := []struct {
		name       string
		caSecret   kube.CASecretConfig
		bundle     kube.TrustBundleConfig
		wantSecret cache.ByObject
		wantBundle cache.ByObject
	}{
		{
			name:       "in the controller's namespace",
			caSecret:   kube.CASecretConfig{Name: "cluster-ca"},
			bundle:     kube.TrustBundleConfig{Name: "trusted-siblings", Key: "ca.crt"},
			wantSecret: byName("aop-system", "cluster-ca"),
			wantBundle: byName("aop-system", "trusted-siblings"),
		},
		{
			name:       "in namespaces of their own",
			caSecret:   kube.CASecretConfig{Namespace: "pki", Name: "eu-1-ca"},
			bundle:     kube.TrustBundleConfig{Namespace: "trust", Name: "siblings", Key: "bundle.pem"},
			wantSecret: byName("pki", "eu-1-ca"),
			wantBundle: byName("trust", "siblings"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := params()
			p.CASecret = tt.caSecret
			p.TrustBundle = tt.bundle

			byObject := options(t, p).Cache.ByObject
			require.Len(t, byObject, 2, "only Secrets and ConfigMaps are scoped; the rest is cluster-wide")

			for obj, scope := range byObject {
				switch obj.(type) {
				case *corev1.Secret:
					assertScope(t, tt.wantSecret, scope)
				case *corev1.ConfigMap:
					assertScope(t, tt.wantBundle, scope)
				default:
					assert.Failf(t, "unexpected scoped type", "%T", obj)
				}
			}
		})
	}
}

func TestManagerOptionsScheme(t *testing.T) {
	scheme := options(t, params()).Scheme

	for _, obj := range []runtime.Object{
		&gatewayv1.Gateway{},
		&gatewayv1.GatewayClass{},
		&gatewayv1.HTTPRoute{},
		&gatewayv1.GRPCRoute{},
		&corev1.Secret{},
		&corev1.ConfigMap{},
		&corev1.Namespace{},
		&corev1.Event{},
		&coordinationv1.Lease{},
	} {
		_, _, err := scheme.ObjectKinds(obj)
		assert.NoError(t, err, "%T", obj)
	}
}

func TestResolveNamespace(t *testing.T) {
	inCluster := filepath.Join(t.TempDir(), "namespace")
	require.NoError(t, os.WriteFile(inCluster, []byte("aop-system\n"), 0o600))

	missing := filepath.Join(t.TempDir(), "namespace")

	tests := []struct {
		name    string
		config  kube.Config
		path    string
		want    kube.Namespace
		wantErr error
	}{
		{name: "configured", config: kube.Config{Namespace: "ops"}, path: inCluster, want: "ops"},
		{name: "in the cluster", path: inCluster, want: "aop-system"},
		{name: "outside a cluster unconfigured", path: missing, wantErr: kube.ErrNoNamespace},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := kube.ResolveNamespace(tt.config, tt.path)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func byName(namespace, name string) cache.ByObject {
	return cache.ByObject{
		Namespaces: map[string]cache.Config{namespace: {}},
		Field:      fields.OneTermEqualSelector("metadata.name", name),
	}
}

func assertScope(t *testing.T, want, got cache.ByObject) {
	t.Helper()

	assert.Equal(t, want.Namespaces, got.Namespaces)
	require.NotNil(t, got.Field)
	assert.Equal(t, want.Field.String(), got.Field.String())
}
