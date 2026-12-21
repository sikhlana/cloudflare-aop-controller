package discovery

import (
	"go.uber.org/fx"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/zones"
)

// Module provides Discovery, resolving hostnames through Zones.
var Module = fx.Module("discovery",
	fx.Provide(
		New,
		func(z *zones.Zones) Resolver { return z },
	),
)
