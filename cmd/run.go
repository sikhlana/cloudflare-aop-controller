package cmd

import (
	"github.com/spf13/cobra"
	"go.uber.org/fx"

	"go.saifmahmud.name/pkg/http/httphealth"
	"go.saifmahmud.name/pkg/http/httpserver"
	"go.saifmahmud.name/pkg/kernel"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/controller"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/metrics"
)

func newRunCommand(k kernel.App) *cobra.Command {
	return k.Command("run", "Run the controller, the metrics server and the health probes until stopped", runRunners())
}

// runRunners opts run in to its runners. The graph test runs the same set.
func runRunners() fx.Option {
	return fx.Options(
		controller.ProvideRunner(),
		httpserver.ProvideRunner(metrics.Name),
		httphealth.ProvideRunner(),
	)
}
