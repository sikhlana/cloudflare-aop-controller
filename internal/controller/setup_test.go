package controller_test

import (
	"log/slog"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/controller"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/zones"
)

// setUp sets a reconciler with settings up against a fresh, unstarted manager, which never reaches its API server.
func setUp(t *testing.T, settings controller.Settings) error {
	t.Helper()

	mgr, err := manager.New(&rest.Config{Host: "https://127.0.0.1:1"}, manager.Options{
		Logger:                 logr.Discard(),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	require.NoError(t, err)

	logger := slog.New(slog.DiscardHandler)
	z := zones.New(zones.Params{Logger: logger})

	rec, err := controller.New(controller.Params{
		Zones:         z,
		Timing:        controller.TimingConfig{ResyncInterval: resync, AdoptedRecheckInterval: recheck},
		Settings:      settings,
		MeterProvider: noop.NewMeterProvider(),
		Logger:        logger,
	})
	require.NoError(t, err)

	return rec.SetupWithManager(mgr, z)
}

// TestControllerNameValidation keeps controller-runtime's check that controller names are unique in a process unless
// the developer setting turns it off, as only tests running several managers in one process need.
func TestControllerNameValidation(t *testing.T) {
	t.Run("kept by default", func(t *testing.T) {
		// The first may already have been refused in a repeated run: the name stays taken for the process.
		_ = setUp(t, controller.Settings{})

		require.ErrorContains(t, setUp(t, controller.Settings{}), "already exists")
	})

	t.Run("skipped when set", func(t *testing.T) {
		require.NoError(t, setUp(t, controller.Settings{SkipNameValidation: true}))
		require.NoError(t, setUp(t, controller.Settings{SkipNameValidation: true}))
	})
}
