package cmd_test

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"k8s.io/client-go/rest"

	"go.saifmahmud.name/pkg/kernelrun"
	"go.saifmahmud.name/pkg/log"

	"go.saifmahmud.name/cloudflare-aop-controller/cmd"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/app"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/cleanup"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
)

// TestCleanupGraph resolves cleanup's whole graph, with the same modules run uses, without running it, as app.New
// builds it, so a missing provider fails here rather than as a crash at uninstall.
func TestCleanupGraph(t *testing.T) {
	err := fx.ValidateApp(
		log.Module,
		app.Config(""),
		app.ProcessLoggers(),
		app.Modules(),
		cmd.CleanupRunners(),
		fx.Invoke(fx.Annotate(func([]kernelrun.Runner) {}, fx.ParamTags(kernelrun.RunnerGroup))),
	)
	require.NoError(t, err)
}

// TestCleanupRunsNoServer builds cleanup's runners over stand-ins for the cleanup runner's own dependencies alone, so a
// metrics server or health probes among them would fail to build: its only runner is the one-shot cleanup.
func TestCleanupRunsNoServer(t *testing.T) {
	var runners []kernelrun.Runner

	require.NoError(t, fx.New(
		fx.NopLogger,
		cmd.CleanupRunners(),
		fx.Supply(
			&rest.Config{Host: "https://127.0.0.1:1"},
			leaves.ClusterName("eu-1"),
			cloudflare.Config{},
			kube.Namespace("aop-system"),
			kube.LeaderElectionConfig{Enabled: true, ID: "cloudflare-aop-controller"},
			cleanup.Config{},
			slog.New(slog.DiscardHandler),
		),
		fx.Provide(
			func() cleanup.ClusterState { return nil },
			func() cleanup.ZoneList { return nil },
			func() cleanup.StoredRecord { return nil },
			func() cleanup.Cloudflare { return nil },
			func() cleanup.Scaler { return nil },
		),
		fx.Invoke(fx.Annotate(func(rs []kernelrun.Runner) { runners = rs }, fx.ParamTags(kernelrun.RunnerGroup))),
	).Err())

	require.Len(t, runners, 1)
	assert.Equal(t, cleanup.DefaultRunnerName, runners[0].Name)
	assert.True(t, runners[0].OneShot, "a signal fails it rather than stopping it cleanly")
}
