// Package zones resolves each hostname to the Cloudflare zone that owns it, against the last complete listing of the
// zones the token can see, and lists them on the leader.
package zones

//go:generate go tool mockgen -destination=mock_lister_test.go -package=zones_test . Lister

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"go.uber.org/fx"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
)

// Lister lists the zones the token can see, failing if any page fails. internal/cloudflare's Client implements it.
type Lister interface {
	ListZones(ctx context.Context) ([]cloudflare.Zone, error)
}

// Outcome is what resolving a hostname found.
type Outcome int

const (
	// Resolved is a hostname whose owning zone is managed.
	Resolved Outcome = iota

	// NotListed is any hostname before the first complete listing: neither resolved nor reported.
	NotListed

	// NoZone is a hostname no listed zone owns: skipped and reported.
	NoZone

	// NotAllowed is a hostname whose owning zone is outside the allowlist: skipped and reported, never assigned to a
	// shorter zone the allowlist holds.
	NotAllowed
)

// Resolution is a hostname's owning zone and what resolving it found. Zone is set when Outcome is Resolved or
// NotAllowed.
type Resolution struct {
	Zone    cloudflare.Zone
	Outcome Outcome
}

// Params is what New takes from the graph.
type Params struct {
	fx.In

	Lister Lister
	Config cloudflare.Config
	Logger *slog.Logger
}

// Zones holds the last complete listing of the token's zones and resolves hostnames against it. Its runnable keeps
// the listing current; every other method is safe to call from any goroutine.
type Zones struct {
	lister    Lister
	allowlist []string
	logger    *slog.Logger
	listing   atomic.Pointer[map[string]cloudflare.Zone]
	events    chan event.TypedGenericEvent[cloudflare.Zone]
}

// New returns Zones with nothing listed yet: every hostname resolves as NotListed until the runnable's first complete
// listing.
func New(p Params) *Zones {
	return &Zones{
		lister:    p.Lister,
		allowlist: p.Config.Zones,
		logger:    p.Logger,
		events:    make(chan event.TypedGenericEvent[cloudflare.Zone]),
	}
}

// Resolve returns the zone that owns hostname, the listed zone with the longest suffix of it, whole labels only.
func (z *Zones) Resolve(hostname string) Resolution {
	listing := z.listing.Load()

	if listing == nil {
		return Resolution{Outcome: NotListed}
	}

	for name := hostname; ; {
		if zone, ok := (*listing)[name]; ok {
			if !z.allowed(zone.Name) {
				return Resolution{Zone: zone, Outcome: NotAllowed}
			}

			return Resolution{Zone: zone, Outcome: Resolved}
		}

		var found bool

		if _, name, found = strings.Cut(name, "."); !found {
			return Resolution{Outcome: NoZone}
		}
	}
}

// Unmanaged returns the recorded zones outside the allowlist: the controller leaves their links and leaves as they
// are, makes no call there, and reports each once. Without an allowlist every zone is managed.
func (z *Zones) Unmanaged(recorded []string) []string {
	var out []string

	for _, name := range recorded {
		if !z.allowed(name) {
			out = append(out, name)
		}
	}

	return out
}

// Events carries each allowed zone the first time a complete listing holds it, for the controller's channel source.
func (z *Zones) Events() <-chan event.TypedGenericEvent[cloudflare.Zone] {
	return z.events
}

// Runnable returns the leader-only runnable that lists the zones at once and then every interval. A complete listing
// replaces the last and sends each allowed zone not sent before; a failed one keeps the last and is logged.
func (z *Zones) Runnable(interval time.Duration) manager.Runnable {
	return &lister{zones: z, interval: interval}
}

func (z *Zones) allowed(name string) bool {
	return len(z.allowlist) == 0 || slices.Contains(z.allowlist, name)
}

type lister struct {
	zones    *Zones
	interval time.Duration
}

// Start lists until ctx ends.
func (l *lister) Start(ctx context.Context) error {
	ticker := time.NewTicker(l.interval)
	defer ticker.Stop()

	sent := map[string]bool{}

	for {
		l.list(ctx, sent)

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// NeedLeaderElection is true: only the leader calls Cloudflare.
func (*lister) NeedLeaderElection() bool {
	return true
}

func (l *lister) list(ctx context.Context, sent map[string]bool) {
	listed, err := l.zones.lister.ListZones(cloudflare.Periodic(ctx))
	if err != nil {
		if ctx.Err() == nil {
			l.zones.logger.WarnContext(ctx, "listing zones failed; keeping the last complete list",
				slog.String("error", err.Error()))
		}

		return
	}

	listing := make(map[string]cloudflare.Zone, len(listed))

	for _, zone := range listed {
		listing[zone.Name] = zone
	}

	l.zones.listing.Store(&listing)

	for _, zone := range listed {
		if sent[zone.Name] || !l.zones.allowed(zone.Name) {
			continue
		}

		select {
		case l.zones.events <- event.TypedGenericEvent[cloudflare.Zone]{Object: zone}:
			sent[zone.Name] = true
		case <-ctx.Done():
			return
		}
	}
}
