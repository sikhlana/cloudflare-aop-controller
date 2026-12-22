package zones

import "go.uber.org/fx"

// Module provides Zones, listing through the Lister the graph provides: internal/controller's, which counts its calls.
// The controller adds its runnable to the manager.
var Module = fx.Module("zones",
	fx.Provide(New),
)
