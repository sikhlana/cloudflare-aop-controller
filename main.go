// Command cloudflare-aop-controller keeps Cloudflare per-hostname Authenticated Origin Pulls in step with the
// hostnames Gateway API routes serve.
package main

import (
	"go.saifmahmud.name/pkg/cli"

	"go.saifmahmud.name/cloudflare-aop-controller/cmd"
)

func main() {
	cli.Main(cmd.Root)
}
