package cmd

import (
	"github.com/spf13/cobra"
	"go.uber.org/fx"

	"go.saifmahmud.name/pkg/kernel"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cleanup"
)

func newCleanupCommand(k kernel.App) *cobra.Command {
	return k.Command(
		"cleanup",
		"Clear this cluster's links and leaves from every zone it may have touched, then exit; zero only when nothing is left",
		cleanupRunners(),
	)
}

// cleanupRunners opts cleanup in to its one-shot runner and no servers. The graph test runs the same set.
func cleanupRunners() fx.Option {
	return cleanup.ProvideRunner()
}
