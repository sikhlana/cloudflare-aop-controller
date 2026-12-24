// Package cmd wires the command tree. Commands only pick the runners their app runs; behaviour lives in internal/.
package cmd

import (
	"github.com/spf13/cobra"

	"go.saifmahmud.name/pkg/cli"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/app"
)

// Root returns the program's command tree.
func Root() *cobra.Command {
	k := app.New()

	root := k.RootCommand(app.Name,
		"Keeps Cloudflare per-hostname Authenticated Origin Pulls in step with the hostnames Gateway API routes serve")
	root.AddCommand(
		cli.NewVersionCommand(),
		newRunCommand(k),
		newCleanupCommand(k),
	)

	return root
}
