package cmd_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"

	"go.saifmahmud.name/pkg/kernelrun"
	"go.saifmahmud.name/pkg/log"

	"go.saifmahmud.name/cloudflare-aop-controller/cmd"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/app"
)

// TestRunGraph resolves run's whole graph without running it, as app.New builds it, so a missing provider fails here
// rather than as a crash at boot.
func TestRunGraph(t *testing.T) {
	err := fx.ValidateApp(
		log.Module,
		app.Config(""),
		app.ProcessLoggers(),
		app.Modules(),
		cmd.RunRunners(),
		fx.Invoke(fx.Annotate(func([]kernelrun.Runner) {}, fx.ParamTags(kernelrun.RunnerGroup))),
	)
	require.NoError(t, err)
}
