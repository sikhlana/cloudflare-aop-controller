package cloudflare

import "go.uber.org/fx"

// Module provides the Client, built only in the commands that use it.
var Module = fx.Module("cloudflare",
	fx.Provide(New),
)
