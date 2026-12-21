package kube

import (
	"fmt"
	"log/slog"
	"time"

	"github.com/go-logr/logr"
	"go.uber.org/fx"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// GracefulShutdownTimeout bounds the manager's runnables once the run is cancelled: under kernel's 15s stop timeout
// and the chart's 30s grace period.
const GracefulShutdownTimeout = 10 * time.Second

// disabled turns off one of controller-runtime's own servers: the app serves metrics and probes through pkg.
const disabled = "0"

// Settings are the developer's settings for the manager's leader election: the same in every environment, so code,
// not operator config. Each zero field keeps controller-runtime's default; tests shorten them.
type Settings struct {
	// LeaseDuration is how long standbys wait before taking an unrenewed lease.
	LeaseDuration time.Duration

	// RenewDeadline is how long the leader keeps trying to renew before it gives the lease up.
	RenewDeadline time.Duration

	// RetryPeriod is how often every replica tries to take or renew the lease.
	RetryPeriod time.Duration
}

// WithSettings supplies the manager's Settings.
func WithSettings(s Settings) fx.Option {
	return fx.Supply(s)
}

// ManagerParams is what NewManager takes from the graph.
type ManagerParams struct {
	fx.In

	RestConfig     *rest.Config
	Namespace      Namespace
	CASecret       CASecretConfig
	TrustBundle    TrustBundleConfig
	LeaderElection LeaderElectionConfig
	Settings       Settings `optional:"true"`
	Logger         *slog.Logger
}

// NewManager returns controller-runtime's manager: its caches, its client and its leader election. It starts nothing;
// the controller runner starts it.
func NewManager(p ManagerParams) (manager.Manager, error) {
	opts, err := managerOptions(p)
	if err != nil {
		return nil, err
	}

	mgr, err := ctrl.NewManager(p.RestConfig, opts)
	if err != nil {
		return nil, fmt.Errorf("creating the manager: %w", err)
	}

	return mgr, nil
}

func managerOptions(p ManagerParams) (manager.Options, error) {
	scheme, err := newScheme()
	if err != nil {
		return manager.Options{}, err
	}

	return manager.Options{
		Scheme:                        scheme,
		Logger:                        logr.FromSlogHandler(p.Logger.Handler()),
		Metrics:                       metricsserver.Options{BindAddress: disabled},
		HealthProbeBindAddress:        disabled,
		LeaderElection:                p.LeaderElection.Enabled,
		LeaderElectionID:              p.LeaderElection.ID,
		LeaderElectionNamespace:       string(p.Namespace),
		LeaderElectionReleaseOnCancel: true,
		LeaseDuration:                 durationOrDefault(p.Settings.LeaseDuration),
		RenewDeadline:                 durationOrDefault(p.Settings.RenewDeadline),
		RetryPeriod:                   durationOrDefault(p.Settings.RetryPeriod),
		GracefulShutdownTimeout:       new(GracefulShutdownTimeout),
		Controller:                    config.Controller{EnableWarmup: new(true)},
		Cache: cache.Options{
			ByObject: map[client.Object]cache.ByObject{
				&corev1.Secret{}: byName(orNamespace(p.CASecret.Namespace, p.Namespace), p.CASecret.Name),
				&corev1.ConfigMap{}: byName(
					orNamespace(p.TrustBundle.Namespace, p.Namespace),
					p.TrustBundle.Name,
				),
			},
		},
	}, nil
}

// newScheme holds the types the controller reads and writes: Kubernetes' own and Gateway API v1.
func newScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()

	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("registering Kubernetes types: %w", err)
	}

	if err := gatewayv1.Install(scheme); err != nil {
		return nil, fmt.Errorf("registering Gateway API types: %w", err)
	}

	return scheme, nil
}

// byName caches only the object of one name in one namespace. The API server honours a matching metadata.name field
// selector for list and watch, so RBAC can grant them by resourceNames.
func byName(namespace, name string) cache.ByObject {
	return cache.ByObject{
		Namespaces: map[string]cache.Config{namespace: {}},
		Field:      fields.OneTermEqualSelector("metadata.name", name),
	}
}

// durationOrDefault returns nil, controller-runtime's default, for a zero duration.
func durationOrDefault(d time.Duration) *time.Duration {
	if d == 0 {
		return nil
	}

	return new(d)
}
