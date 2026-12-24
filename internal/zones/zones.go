// Package zones resolves each hostname to the Cloudflare zone that owns it, against the last complete listing of the
// zones the token can see, and lists them on the leader.
package zones

//go:generate go tool mockgen -destination=mock_lister_test.go -package=zones_test . Lister

import (
	"context"
	"log/slog"
	"maps"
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

	// Clearing is a hostname whose owning zone is listed for clearing: skipped and reported, never assigned to a
	// shorter zone, with or without an allowlist.
	Clearing
)

// Resolution is a hostname's owning zone and what resolving it found. Zone is set when Outcome is Resolved,
// NotAllowed or Clearing.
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
// the listing current, or List lists once; every other method is safe to call from any goroutine.
type Zones struct {
	lister    Lister
	allowlist []string
	clear     []string
	logger    *slog.Logger
	listing   atomic.Pointer[map[string]cloudflare.Zone]
	events    chan event.TypedGenericEvent[cloudflare.Zone]
}

// New returns Zones with nothing listed yet: every hostname resolves as NotListed until the first complete listing.
func New(p Params) *Zones {
	return &Zones{
		lister:    p.Lister,
		allowlist: p.Config.Zones,
		clear:     p.Config.ClearZones,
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
			switch {
			case z.Clearing(zone.Name):
				return Resolution{Zone: zone, Outcome: Clearing}
			case !z.Managed(zone.Name):
				return Resolution{Zone: zone, Outcome: NotAllowed}
			default:
				return Resolution{Zone: zone, Outcome: Resolved}
			}
		}

		var found bool

		if _, name, found = strings.Cut(name, "."); !found {
			return Resolution{Outcome: NoZone}
		}
	}
}

// Stale reports whether the last complete listing no longer holds zone as it is: its name is gone, or now names a zone
// with another ID, as when a zone is deleted and added again. Before the first complete listing nothing is stale.
func (z *Zones) Stale(zone cloudflare.Zone) bool {
	listing := z.listing.Load()

	if listing == nil {
		return false
	}

	listed, ok := (*listing)[zone.Name]

	return !ok || listed.ID != zone.ID
}

// Unmanaged returns the recorded zones outside the allowlist and not listed for clearing: the controller leaves their
// links and leaves as they are, makes no call there, and reports each once. Without an allowlist every zone not listed
// for clearing is managed.
func (z *Zones) Unmanaged(recorded []string) []string {
	var out []string

	for _, name := range recorded {
		if !z.Managed(name) && !z.Clearing(name) {
			out = append(out, name)
		}
	}

	return out
}

// Managed reports whether the zone of that name is managed: not listed for clearing, and on the allowlist when there
// is one.
func (z *Zones) Managed(name string) bool {
	return !z.Clearing(name) && (len(z.allowlist) == 0 || slices.Contains(z.allowlist, name))
}

// Clearing reports whether the zone of that name is listed for clearing.
func (z *Zones) Clearing(name string) bool {
	return slices.Contains(z.clear, name)
}

// List lists the zones once, for a command that runs no runnable: a complete listing replaces the last, so hostnames
// resolve against it, and is returned with one zone per name, sorted by name. A failed one keeps the last and returns
// the error. It sends nothing on the events.
func (z *Zones) List(ctx context.Context) ([]cloudflare.Zone, error) {
	listing, _, err := z.refresh(ctx)
	if err != nil {
		return nil, err
	}

	return slices.SortedFunc(maps.Values(listing), func(a, b cloudflare.Zone) int {
		return strings.Compare(a.Name, b.Name)
	}), nil
}

// Events carries, for the controller's channel source, each managed zone and each zone listed for clearing that a
// complete listing holds and the complete listing before it didn't hold with that ID, then the zero Zone, marking the
// listing complete.
func (z *Zones) Events() <-chan event.TypedGenericEvent[cloudflare.Zone] {
	return z.events
}

// Runnable returns the leader-only runnable that lists the zones at once and then every interval. A complete listing
// replaces the last and sends each managed or clear-listed zone the last didn't hold with its ID, then the zero Zone;
// a failed one keeps the last, sends nothing and is logged. A zone listed for clearing that the token doesn't list is
// logged once.
func (z *Zones) Runnable(interval time.Duration) manager.Runnable {
	return &lister{zones: z, interval: interval}
}

// refresh lists the zones and, when every page came back, stores the listing and returns it with the zones in the order
// they came.
func (z *Zones) refresh(ctx context.Context) (map[string]cloudflare.Zone, []cloudflare.Zone, error) {
	listed, err := z.lister.ListZones(ctx)
	if err != nil {
		return nil, nil, err
	}

	listing := make(map[string]cloudflare.Zone, len(listed))

	// A name listed twice keeps its lowest ID, so the listing doesn't follow the order zones come in.
	for _, zone := range listed {
		if kept, ok := listing[zone.Name]; !ok || zone.ID < kept.ID {
			listing[zone.Name] = zone
		}
	}

	z.listing.Store(&listing)

	return listing, listed, nil
}

type lister struct {
	zones    *Zones
	interval time.Duration
}

// Start lists until ctx ends.
func (l *lister) Start(ctx context.Context) error {
	ticker := time.NewTicker(l.interval)
	defer ticker.Stop()

	// The zone last sent for each name the last complete listing holds: a name's zone is sent when it's listed again
	// after a listing without it, or the ID kept for it changes.
	sent := map[string]cloudflare.Zone{}

	// The zones listed for clearing already logged as not listed by the token, once per leadership.
	unlisted := map[string]bool{}

	for {
		l.list(ctx, sent, unlisted)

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

func (l *lister) list(ctx context.Context, sent map[string]cloudflare.Zone, unlisted map[string]bool) {
	listing, listed, err := l.zones.refresh(cloudflare.Periodic(ctx))
	if err != nil {
		if ctx.Err() == nil {
			l.zones.logger.WarnContext(ctx, "listing zones failed; keeping the last complete list",
				slog.String("error", err.Error()))
		}

		return
	}

	// A name the listing doesn't hold is forgotten, so its zone is sent again when a later listing holds it: a reconcile
	// in between found it stale and ended its requeues.
	maps.DeleteFunc(sent, func(name string, _ cloudflare.Zone) bool {
		_, ok := listing[name]

		return !ok
	})

	for _, name := range l.zones.clear {
		if _, ok := listing[name]; !ok && !unlisted[name] {
			unlisted[name] = true

			l.zones.logger.WarnContext(
				ctx,
				"a zone listed for clearing isn't one the token lists; nothing is cleared there",
				slog.String("zone", name),
			)
		}
	}

	for _, zone := range listed {
		if listing[zone.Name] != zone || sent[zone.Name] == zone ||
			(!l.zones.Managed(zone.Name) && !l.zones.Clearing(zone.Name)) {
			continue
		}

		if !l.send(ctx, zone) {
			return
		}

		sent[zone.Name] = zone
	}

	l.send(ctx, cloudflare.Zone{})
}

// send sends zone on the events, returning false if ctx ends first.
func (l *lister) send(ctx context.Context, zone cloudflare.Zone) bool {
	select {
	case l.zones.events <- event.TypedGenericEvent[cloudflare.Zone]{Object: zone}:
		return true
	case <-ctx.Done():
		return false
	}
}
