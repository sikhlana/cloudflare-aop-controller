package zones

import (
	"go.uber.org/fx"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
)

// Module provides Zones, listing through the Cloudflare client. The controller adds its runnable to the manager.
var Module = fx.Module("zones",
	fx.Provide(
		New,
		func(c *cloudflare.Client) Lister { return c },
	),
)
