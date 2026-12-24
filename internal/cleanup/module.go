package cleanup

import (
	"go.uber.org/fx"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/links"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/zones"
)

// Module provides the cleanup command's consumer interfaces over the Cloudflare client, the record, the zone list and
// the manager's client; internal/app supplies its ClusterState. Nothing is built until a command's runners need it.
var Module = fx.Module("cleanup",
	fx.Provide(
		NewScaler,
		func(c *cloudflare.Client) Cloudflare { return c },
		func(r *links.Record) StoredRecord { return r },
		func(z *zones.Zones) ZoneList { return z },
	),
)
