package links

import "go.uber.org/fx"

// Module provides the Record, built only in the commands that use it.
var Module = fx.Module("links",
	fx.Provide(NewRecord),
)
