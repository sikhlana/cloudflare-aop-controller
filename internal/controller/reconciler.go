package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	otelmetric "go.opentelemetry.io/otel/metric"
	"go.uber.org/fx"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cleanup"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/zones"
)

// noZone is the workqueue key that stands for no zone: every watched change and every complete zone listing enqueues
// it, and its reconcile only reports the hostnames discovery skipped, so they're reported with no zone managed.
var noZone = cloudflare.Zone{}

// The problems reported once until they change, by kind.
const (
	problemBundle     = "bundle"
	problemCA         = "ca"
	problemCAExpiring = "ca-expiring"
)

// Params is what New takes from the graph.
type Params struct {
	fx.In

	Cloudflare    Cloudflare
	State         ClusterState
	Record        Record
	Events        Events
	Zones         *zones.Zones
	ClusterName   leaves.ClusterName
	Leaves        leaves.Config
	Timing        TimingConfig
	Settings      Settings `optional:"true"`
	MeterProvider otelmetric.MeterProvider
	Logger        *slog.Logger
}

// Reconciler reconciles one managed zone at a time: it links the zone's desired hostnames, rotates and trims this
// cluster's leaves there, and voids the links it no longer needs, keeping an in-memory view of the zone between
// reconciles so a quiet zone costs only the resync and the adopted re-checks. It runs only on the leader; its view and
// the record it loads last as long as the leadership, which ends with the process.
type Reconciler struct {
	cloudflare Cloudflare
	state      ClusterState
	record     Record
	events     Events
	zones      *zones.Zones
	name       leaves.ClusterName
	leaves     leaves.Config
	timing     TimingConfig
	now        func() time.Time
	poll       time.Duration
	skipNames  bool
	logger     *slog.Logger
	metrics    *instruments

	// loadMu serialises the record's one load per leadership.
	loadMu sync.Mutex
	loaded bool

	// mu guards everything below: the zones' views; by ID, the zones listed for clearing that are cleared, each such
	// zone's settled hostnames, held from its first clearing on, and what's left there that was logged; and what was
	// reported across zones.
	mu       sync.Mutex
	views    map[string]*zoneView
	cleared  map[string]bool
	settled  map[string]map[string]bool
	leftover map[string]map[leftKey]bool
	reported map[string]string
	skipped  map[discovery.Skipped]bool
	active   map[string]bool
	ready    map[discovery.RouteRef]bool
	series   map[string]*zoneSeries

	// failures holds, by zone ID, the failure last reported and the Gateways told of it, cleared by a clean reconcile.
	failures map[string]*failure
}

// failure is a zone's ongoing failure: its stable key, and the Gateways told of it.
type failure struct {
	key  string
	told map[types.NamespacedName]bool
}

// New returns a Reconciler with nothing loaded: each zone's first reconcile on the leader loads the record, once, and
// resyncs the zone in full.
func New(p Params) (*Reconciler, error) {
	m, err := newInstruments(p.MeterProvider)
	if err != nil {
		return nil, err
	}

	r := &Reconciler{
		cloudflare: p.Cloudflare,
		state:      p.State,
		record:     p.Record,
		events:     p.Events,
		zones:      p.Zones,
		name:       p.ClusterName,
		leaves:     p.Leaves,
		timing:     p.Timing,
		now:        p.Settings.clock(),
		poll:       p.Settings.activationPoll(),
		skipNames:  p.Settings.SkipNameValidation,
		logger:     p.Logger,
		metrics:    m,
		views:      map[string]*zoneView{},
		cleared:    map[string]bool{},
		settled:    map[string]map[string]bool{},
		leftover:   map[string]map[leftKey]bool{},
		reported:   map[string]string{},
		skipped:    map[discovery.Skipped]bool{},
		active:     map[string]bool{},
		ready:      map[discovery.RouteRef]bool{},
		series:     map[string]*zoneSeries{},
		failures:   map[string]*failure{},
	}

	if _, regErr := m.meter.RegisterCallback(r.observe, m.desired, m.linked, m.pending, m.leaves, m.previousCA,
		m.siblingExpired, m.earliestExpiry, m.recheckCycle); regErr != nil {
		return nil, fmt.Errorf("registering the observed gauges: %w", regErr)
	}

	return r, nil
}

// Reconcile brings zone's links and this cluster's leaves there in step with the desired hostnames. It stops at the
// first failed call, changing nothing after it, and returns its error for the workqueue to retry under backoff; on
// success it asks to come back when the zone's next timed work is due. Without a readable trust bundle it makes no
// call at all and leaves the metrics as they were.
func (r *Reconciler) Reconcile(ctx context.Context, zone cloudflare.Zone) (reconcile.Result, error) {
	// The reconcile's time is taken before the desired hostnames are read, so a void is never due against a desired set
	// older than the clock it was timed by.
	began, now := time.Now(), r.now()

	desired, err := r.state.Desired(ctx)
	if err != nil {
		return reconcile.Result{}, err
	}

	// Skipped hostnames are reported from the no-zone key alone, which every watched change and every complete zone
	// listing enqueue, so they need no managed zone, Cloudflare call or bundle, and the workqueue runs one at a time.
	if zone == noZone {
		r.reportSkipped(ctx, desired.Skipped)

		return reconcile.Result{}, nil
	}

	if r.zones.Stale(zone) {
		r.logger.DebugContext(ctx, "dropping a zone the zone list no longer holds with this ID",
			slog.String("zone", zone.Name), slog.String("zone_id", zone.ID))
		r.dropZone(zone)

		return reconcile.Result{}, nil
	}

	gateways := allGateways(desired)
	pki := r.state.PKI(ctx)

	if pki.BundleErr != nil {
		r.reportOnce(ctx, problemBundle, pki.BundleErr.Error(), gateways, "TrustBundleUnreadable", "Link",
			"the trust bundle can't be read, so nothing is written to Cloudflare until it can: %v", pki.BundleErr)

		// Reported, not retried: the bundle ConfigMap's watch starts work once it's readable. It doesn't enqueue a zone
		// listed for clearing, which comes back at the resync instead.
		if r.zones.Clearing(zone.Name) {
			return reconcile.Result{RequeueAfter: r.timing.ResyncInterval}, nil
		}

		return reconcile.Result{}, nil
	}

	r.clearReport(problemBundle)

	if r.zones.Clearing(zone.Name) {
		if err = r.loadRecord(ctx); err != nil {
			return reconcile.Result{}, err
		}

		return r.clearZone(ctx, zone, desired, pki.Bundle)
	}

	ca := r.usableCA(ctx, pki, now, gateways)

	if err = r.loadRecord(ctx); err != nil {
		return reconcile.Result{}, err
	}

	run := r.newRun(zone, desired, pki.Bundle, ca, now)
	res, err := run.reconcile(ctx)

	r.recordMetrics(ctx, run, pki, err, time.Since(began))
	r.reportReady(ctx, run, desired)

	if err != nil {
		r.reportFailure(ctx, run, err)

		return reconcile.Result{}, err
	}

	r.mu.Lock()
	delete(r.failures, zone.ID)
	r.mu.Unlock()

	return res, nil
}

// clearZone clears a zone listed for clearing of this cluster's links and leaves, voiding own links at once, with the
// routine the cleanup command runs. While something is left, notCleared logs it and says when to come back. Once
// nothing is, it logs the zone cleared and makes no further call there this leadership, logging at Warn any call that
// failed meanwhile. A clearing its context cut short fails the reconcile and is never taken as cleared. The zone's
// first clearing this leadership is change-driven; the later ones are periodic and don't read again the hostnames an
// earlier one settled. Its calls are counted under the zone; the per-zone gauges aren't reported for it.
func (r *Reconciler) clearZone(ctx context.Context, zone cloudflare.Zone, desired discovery.Result,
	bundle leaves.Bundle,
) (reconcile.Result, error) {
	r.mu.Lock()
	cleared := r.cleared[zone.ID]
	settled, again := r.settled[zone.ID]
	r.mu.Unlock()

	if cleared {
		return reconcile.Result{}, nil
	}

	clearCtx := ctx

	if again {
		clearCtx = cloudflare.Periodic(ctx)
	}

	out := cleanup.Clear(clearCtx, cleanup.Zone{
		Zone:       zone,
		Served:     cleanup.Served(desired, zone.Name),
		Settled:    settled,
		Policy:     leaves.Policy{Name: r.name, Bundle: bundle, RenewBefore: r.leaves.RenewBefore},
		Cloudflare: &metered{next: r.cloudflare, calls: r.metrics.calls, zone: zone.Name},
		Record:     r.record,
		Logger:     r.logger,
	})

	r.mu.Lock()
	r.settled[zone.ID] = out.Settled
	r.mu.Unlock()

	if ctx.Err() != nil {
		return reconcile.Result{}, out.Err
	}

	if len(out.Left) > 0 {
		return r.notCleared(ctx, zone, out)
	}

	if out.Err != nil {
		r.logger.WarnContext(ctx, "a call failed while clearing the zone, but nothing of this cluster's is left there",
			slog.String("zone", zone.Name), slog.String("error", out.Err.Error()))
	}

	r.mu.Lock()
	r.cleared[zone.ID] = true
	r.mu.Unlock()

	r.logger.InfoContext(ctx, "cleared zone", slog.String("zone", zone.Name))

	return reconcile.Result{}, nil
}

// leftKey names one thing left in a zone listed for clearing, whatever error each clearing that left it met.
type leftKey struct {
	hostname    string
	certificate string
	reason      cleanup.Reason
}

// notCleared handles a clearing of a listed zone that left something. It logs each thing left at Warn once per
// leadership, so the operator sees why `cleared zone` doesn't come. A failed call fails the reconcile, for the
// workqueue's backoff; a refused delete comes back after the activation poll when the clearing made progress, since
// Cloudflare is then likely still settling its voids; anything else comes back at the resync.
func (r *Reconciler) notCleared(ctx context.Context, zone cloudflare.Zone, out cleanup.Outcome) (reconcile.Result,
	error,
) {
	r.mu.Lock()

	logged := r.leftover[zone.ID]

	if logged == nil {
		logged = map[leftKey]bool{}
		r.leftover[zone.ID] = logged
	}

	var fresh []cleanup.Left

	for _, l := range out.Left {
		key := leftKey{hostname: l.Hostname, certificate: l.Certificate, reason: l.Reason}

		if !logged[key] {
			logged[key] = true

			fresh = append(fresh, l)
		}
	}

	r.mu.Unlock()

	for _, l := range fresh {
		r.logger.LogAttrs(ctx, slog.LevelWarn, "left in a zone listed for clearing", l.Attrs()...)
	}

	switch {
	case out.Err != nil:
		r.logger.WarnContext(ctx, "clearing the zone failed; what failed stays as it is",
			slog.String("zone", zone.Name), slog.String("error", out.Err.Error()))

		return reconcile.Result{}, out.Err
	case out.DeleteFailed && out.Progressed:
		return reconcile.Result{RequeueAfter: r.poll}, nil
	default:
		return reconcile.Result{RequeueAfter: r.timing.ResyncInterval}, nil
	}
}

// usableCA returns the CA when it may mint, or nil after reporting why not. A CA expiring within the renewal point
// still mints, capping each leaf at its own expiry, and is reported.
func (r *Reconciler) usableCA(ctx context.Context, pki PKI, now time.Time, gateways []types.NamespacedName) *leaves.CA {
	err := pki.CAErr
	if err == nil {
		err = leaves.Usable(pki.CA, pki.Bundle, now)
	}

	if err != nil {
		r.clearReport(problemCAExpiring)
		r.reportOnce(ctx, problemCA, err.Error(), gateways, "CAUnusable", "Mint",
			"the CA can't mint leaves, so none is uploaded and existing leaves and links stay as they are: %v", err)

		return nil
	}

	r.clearReport(problemCA)

	expiry := pki.CA.Certificate.NotAfter

	if expiry.Sub(now) <= r.leaves.RenewBefore {
		r.reportOnce(ctx, problemCAExpiring, expiry.String(), gateways, "CAExpiring", "Mint",
			"the CA expires at %s, within the renewal point: new leaves expire with it and none is rotated for time "+
				"until the CA is replaced", expiry.UTC().Format(time.RFC3339))
	} else {
		r.clearReport(problemCAExpiring)
	}

	ca := pki.CA

	return &ca
}

// loadRecord loads the record once per leadership, and reports once each recorded zone outside the allowlist, whose
// links and leaves stay as they are with no call made there.
func (r *Reconciler) loadRecord(ctx context.Context) error {
	r.loadMu.Lock()
	defer r.loadMu.Unlock()

	if r.loaded {
		return nil
	}

	recorded, err := r.record.Load(ctx)
	if err != nil {
		return fmt.Errorf("loading the record: %w", err)
	}

	r.loaded = true

	for _, name := range r.zones.Unmanaged(slices.Sorted(maps.Keys(recorded))) {
		r.logger.WarnContext(
			ctx,
			"a recorded zone is outside the zone allowlist; leaving its links and leaves as they are",
			slog.String("zone", name),
			slog.Int("hostnames", len(recorded[name])),
		)
	}

	return nil
}

// view returns the zone's view, by its ID, creating it on the zone's first reconcile; a zone added again with a new ID,
// or listed again after being dropped as stale, starts afresh.
func (r *Reconciler) view(zone string) *zoneView {
	r.mu.Lock()
	defer r.mu.Unlock()

	v, ok := r.views[zone]

	if !ok {
		v = newZoneView()
		r.views[zone] = v
	}

	return v
}

// dropZone forgets a stale zone's view, ongoing failure and clearing, so a zone listed again with the same ID starts
// afresh with a full resync, or a new clearing, and reports a failure anew, and its series, unless a zone of the same
// name with another ID has taken them over.
func (r *Reconciler) dropZone(zone cloudflare.Zone) {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.views, zone.ID)
	delete(r.cleared, zone.ID)
	delete(r.settled, zone.ID)
	delete(r.leftover, zone.ID)
	delete(r.failures, zone.ID)

	if s := r.series[zone.Name]; s != nil && s.zoneID == zone.ID {
		delete(r.series, zone.Name)
	}
}

// reportOnce records an Event on each Gateway, and logs it, unless the same problem was reported last.
func (r *Reconciler) reportOnce(ctx context.Context, kind, value string, gateways []types.NamespacedName,
	reason, action, note string, args ...any,
) {
	r.mu.Lock()
	seen := r.reported[kind] == value
	r.reported[kind] = value
	r.mu.Unlock()

	if seen {
		return
	}

	r.logger.WarnContext(ctx, "reporting a problem to the opted-in Gateways", slog.String("reason", reason),
		slog.String("detail", fmt.Sprintf(note, args...)))
	r.warnGateways(ctx, gateways, reason, action, note, args...)
}

// clearReport forgets a problem once it's resolved, so it's reported again if it comes back.
func (r *Reconciler) clearReport(kind string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.reported, kind)
}

// reportSkipped records an Event on the route for each hostname newly skipped, once across zones until it's no longer
// skipped.
func (r *Reconciler) reportSkipped(ctx context.Context, skipped []discovery.Skipped) {
	r.mu.Lock()

	var fresh []discovery.Skipped

	current := make(map[discovery.Skipped]bool, len(skipped))

	for _, s := range skipped {
		current[s] = true

		if !r.skipped[s] {
			fresh = append(fresh, s)
		}
	}

	r.skipped = current
	r.mu.Unlock()

	for _, s := range fresh {
		var why string

		switch s.Reason {
		case discovery.ReasonWildcard:
			why = "it is still a wildcard after listener matching"
		case discovery.ReasonNoZone:
			why = "no Cloudflare zone the token lists owns it"
		case discovery.ReasonZoneNotAllowed:
			why = "its zone " + s.Zone + " isn't in the zone allowlist"
		case discovery.ReasonZoneClearing:
			why = "its zone " + s.Zone + " is listed for clearing"
		}

		r.logger.DebugContext(ctx, "skipping hostname", slog.String("hostname", s.Hostname), slog.String("reason", why))
		r.events.Eventf(r.routeRef(ctx, s.Route), nil, corev1.EventTypeWarning, "HostnameSkipped", "Link",
			"hostname %s can't be linked: %s", s.Hostname, why)
	}
}

// reportReady records an Event on each route of the zone once every desired hostname it serves, in any zone, is
// linked and active.
func (r *Reconciler) reportReady(ctx context.Context, run *zoneRun, desired discovery.Result) {
	routes := map[discovery.RouteRef][]string{}
	all := map[string]bool{}

	for _, z := range desired.Zones {
		for _, h := range z.Hostnames {
			all[h.Name] = true

			for _, route := range h.Routes {
				routes[route] = append(routes[route], h.Name)
			}
		}
	}

	r.mu.Lock()

	for h := range run.desired {
		r.active[h] = run.linkedActive(h)
	}

	maps.DeleteFunc(r.active, func(h string, _ bool) bool { return !all[h] })
	maps.DeleteFunc(r.ready, func(route discovery.RouteRef, _ bool) bool {
		_, ok := routes[route]

		return !ok
	})

	var ready []discovery.RouteRef

	for route, hostnames := range routes {
		if !servesZone(run, hostnames) {
			continue
		}

		linked := !slices.ContainsFunc(hostnames, func(h string) bool { return !r.active[h] })

		switch {
		case linked && !r.ready[route]:
			r.ready[route] = true
			ready = append(ready, route)
		case !linked:
			delete(r.ready, route)
		}
	}

	r.mu.Unlock()

	for _, route := range ready {
		r.events.Eventf(r.routeRef(ctx, route), nil, corev1.EventTypeNormal, "HostnamesReady", "Link",
			"every hostname the route serves is linked and active in Cloudflare")
	}
}

// reportFailure logs a failed reconcile, and records an Event on the zone's Gateways when Cloudflare failed the call.
func (r *Reconciler) reportFailure(ctx context.Context, run *zoneRun, err error) {
	run.log.WarnContext(ctx, "reconciling the zone failed; nothing after the failure was changed",
		slog.String("error", err.Error()))

	if _, ok := errors.AsType[*callError](err); !ok {
		return
	}

	// One Event per failure and Gateway, not per retry: a Gateway that starts serving the zone meanwhile is told too.
	key := failureKey(err)

	r.mu.Lock()

	f := r.failures[run.zone.ID]

	if f == nil || f.key != key {
		f = &failure{key: key, told: map[types.NamespacedName]bool{}}
		r.failures[run.zone.ID] = f
	}

	var untold []types.NamespacedName

	for _, gw := range run.gateways {
		if !f.told[gw] {
			f.told[gw] = true
			untold = append(untold, gw)
		}
	}

	r.mu.Unlock()

	if len(untold) == 0 {
		return
	}

	if cfErr, ok := errors.AsType[*cloudflare.Error](err); ok && cfErr.StatusCode == http.StatusForbidden {
		r.warnGateways(ctx, untold, "TokenCannotWrite", "Link",
			"the API token isn't allowed to change zone %s, so nothing was changed there: %v", run.zone.Name, err)

		return
	}

	r.warnGateways(ctx, untold, "CloudflareError", "Link",
		"a Cloudflare call in zone %s failed and will be retried; nothing was removed: %v", run.zone.Name, err)
}

// failureKey names a failed call stably across its retries: the operation and, for an error Cloudflare answered, the
// status and its error codes, or else the kind of error, never its full text, which can change per attempt (a local
// port, a timestamp).
func failureKey(err error) string {
	op := ""

	if ce, ok := errors.AsType[*callError](err); ok {
		op = ce.op
	}

	if cfErr, ok := errors.AsType[*cloudflare.Error](err); ok {
		codes := make([]string, 0, len(cfErr.Messages))

		for _, m := range cfErr.Messages {
			code, _, _ := strings.Cut(m, " ")
			codes = append(codes, code)
		}

		return fmt.Sprintf("%s %d %s", op, cfErr.StatusCode, strings.Join(codes, ","))
	}

	if _, ok := errors.AsType[net.Error](err); ok {
		return op + " network"
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return op + " deadline"
	}

	return op + " other"
}

// warnGateways records a warning Event on each Gateway.
func (r *Reconciler) warnGateways(ctx context.Context, gateways []types.NamespacedName, reason, action, note string,
	args ...any,
) {
	for _, gw := range gateways {
		r.events.Eventf(r.gatewayRef(ctx, gw), nil, corev1.EventTypeWarning, reason, action, note, args...)
	}
}

// allGateways returns every opted-in Gateway serving a desired hostname, in any zone, sorted.
func allGateways(desired discovery.Result) []types.NamespacedName {
	seen := map[types.NamespacedName]bool{}

	for _, z := range desired.Zones {
		for _, h := range z.Hostnames {
			for _, gw := range h.Gateways {
				seen[gw] = true
			}
		}
	}

	return slices.SortedFunc(maps.Keys(seen), compareNames)
}

// servesZone reports whether any of a route's hostnames is desired in the run's zone.
func servesZone(run *zoneRun, hostnames []string) bool {
	return slices.ContainsFunc(hostnames, func(h string) bool {
		_, ok := run.desired[h]

		return ok
	})
}

func compareNames(a, b types.NamespacedName) int {
	return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
}
