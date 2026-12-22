package controller

import (
	otelmetric "go.opentelemetry.io/otel/metric"
	"go.uber.org/fx"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/links"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/zones"
)

// Module provides the Reconciler and its consumer interfaces over the Cloudflare client, the record, the manager's
// cache and its event recorder, and the zone list's lister, counted like the reconciler's calls. Nothing is built
// until a command's runners need it.
var Module = fx.Module("controller",
	fx.Provide(
		New,
		NewClusterState,
		NewEvents,
		newZoneLister,
		func(c *cloudflare.Client) Cloudflare { return c },
		func(r *links.Record) Record { return r },
	),
)

// ZoneListerParams is what newZoneLister takes from the graph.
type ZoneListerParams struct {
	fx.In

	Cloudflare    Cloudflare
	MeterProvider otelmetric.MeterProvider
}

// newZoneLister returns the zone list's lister: the Cloudflare client, its calls counted with no zone.
func newZoneLister(p ZoneListerParams) (zones.Lister, error) {
	calls, err := newCallCounter(p.MeterProvider)
	if err != nil {
		return nil, err
	}

	return &metered{next: p.Cloudflare, calls: calls}, nil
}
