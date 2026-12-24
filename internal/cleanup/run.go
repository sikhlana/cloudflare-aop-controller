package cleanup

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"go.uber.org/fx"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"

	"go.saifmahmud.name/pkg/kernelrun"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
)

// DefaultRunnerName is the runner ProvideRunner registers.
const DefaultRunnerName = "cleanup"

// maxNamed bounds the things left a failed run's error names; each is logged with its reason anyway.
const maxNamed = 10

// ErrLeft is a cleanup command that gave up with something of this cluster's left in Cloudflare or the record.
var ErrLeft = errors.New("left in Cloudflare or the record")

// ClusterState is what the cleanup command reads from the cluster, through the manager's API reader since it starts no
// cache. internal/controller's ClusterState implements it.
type ClusterState interface {
	// Desired returns each managed zone's desired hostnames and the hostnames skipped, with the zone of each skipped
	// for a zone outside the allowlist or listed for clearing.
	Desired(ctx context.Context) (discovery.Result, error)

	// Bundle reads the trust bundle, failing when it's missing, unreadable or holds no certificate.
	Bundle(ctx context.Context) (leaves.Bundle, error)
}

// ZoneList is the zone list as the cleanup command uses it. internal/zones' Zones implements it.
type ZoneList interface {
	// List lists the zones once, so hostnames resolve against the listing, and returns one zone per name.
	List(ctx context.Context) ([]cloudflare.Zone, error)

	// Managed reports whether the zone of that name is managed.
	Managed(name string) bool

	// Clearing reports whether the zone of that name is listed for clearing.
	Clearing(name string) bool
}

// StoredRecord is the record as the cleanup command uses it: clearing's Record, loaded before each pass and deleted
// once it names no hostname. internal/links' Record implements it.
type StoredRecord interface {
	Record

	// Load reads the record and returns each zone's hostnames.
	Load(ctx context.Context) (map[string][]string, error)

	// Delete deletes the record while it names no hostname, and keeps it otherwise.
	Delete(ctx context.Context) error
}

// Scaler stops the controller's Deployment. NewScaler implements it through the Deployment's scale subresource.
type Scaler interface {
	// ScaleToZero scales the named Deployment to 0 replicas, failing with a not-found error when it doesn't exist.
	ScaleToZero(ctx context.Context, name string) error
}

// RunnerParams is what the cleanup runner takes from the graph.
type RunnerParams struct {
	fx.In

	RestConfig       *rest.Config
	State            ClusterState
	Zones            ZoneList
	Record           StoredRecord
	Cloudflare       Cloudflare
	Scaler           Scaler
	ClusterName      leaves.ClusterName
	CloudflareConfig cloudflare.Config
	Namespace        kube.Namespace
	LeaderElection   kube.LeaderElectionConfig
	Lease            kube.Settings `optional:"true"`
	Config           Config
	Settings         Settings `optional:"true"`
	Logger           *slog.Logger
}

// ProvideRunner opts a command in to the one-shot cleanup runner: it clears this cluster's links and leaves from every
// zone it may have touched, then returns, nil only when nothing is left. A signal stops it with an error matching
// kernelrun.ErrInterrupted, so the process exits non-zero.
func ProvideRunner() fx.Option {
	return kernelrun.ProvideOneShot(DefaultRunnerName, newRunner)
}

// runner is the cleanup command's run.
type runner struct {
	state      ClusterState
	zones      ZoneList
	record     StoredRecord
	cloudflare Cloudflare
	scaler     Scaler
	lease      *lease
	name       leaves.ClusterName
	clear      []string
	election   bool
	config     Config
	poll       time.Duration
	limit      time.Duration
	logger     *slog.Logger
}

func newRunner(p RunnerParams) (kernelrun.Func, error) {
	l, err := newLease(p.RestConfig, p.Namespace, p.LeaderElection, p.Lease, p.Logger)
	if err != nil {
		return nil, err
	}

	r := &runner{
		state:      p.State,
		zones:      p.Zones,
		record:     p.Record,
		cloudflare: p.Cloudflare,
		scaler:     p.Scaler,
		lease:      l,
		name:       p.ClusterName,
		clear:      p.CloudflareConfig.ClearZones,
		election:   p.LeaderElection.Enabled,
		config:     p.Config,
		poll:       p.Settings.poll(),
		limit:      p.Settings.limit(),
		logger:     p.Logger,
	}

	return r.run, nil
}

// run checks the bundle before anything else, stops the controller, takes its lease and clears every zone while
// holding it. It returns nil once nothing is left, an error naming what's left when it gives up, and ctx's cause when
// ctx ends, never nil, so a signal fails the run.
func (r *runner) run(ctx context.Context) error {
	if _, err := r.state.Bundle(ctx); err != nil {
		return fmt.Errorf("nothing was stopped or written: %w", err)
	}

	if err := r.stop(ctx); err != nil {
		return err
	}

	return r.lease.hold(ctx, r.clearAll)
}

// stop scales the controller's Deployment to 0 when one is named, a Deployment that doesn't exist counting as
// stopped, then waits the stop wait when leader election is off, since no lease says when the controller has stopped.
func (r *runner) stop(ctx context.Context) error {
	if name := r.config.Deployment; name != "" {
		r.logger.InfoContext(ctx, "stopping the controller's Deployment", slog.String("deployment", name))

		err := r.scaler.ScaleToZero(ctx, name)

		switch {
		case apierrors.IsNotFound(err):
			r.logger.InfoContext(ctx, "the controller's Deployment doesn't exist; taking it as stopped",
				slog.String("deployment", name))
		case err != nil:
			return fmt.Errorf("stopping the Deployment %s: %w", name, err)
		}
	}

	if r.election || r.config.StopWait <= 0 {
		return nil
	}

	r.logger.InfoContext(ctx, "waiting for the controller to stop", slog.Duration("stop_wait", r.config.StopWait))

	select {
	case <-time.After(r.config.StopWait):
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// clearAll runs passes over every covered zone until one leaves nothing, waiting the poll after each that leaves
// something. When a pass ends with the limit passed since the last void, forget or delete, or since the first pass
// started without any, it logs each thing left and gives up. It deletes the record once it names no hostname.
func (r *runner) clearAll(ctx context.Context) error {
	progress := time.Now()
	p := &passes{
		covered: map[string]bool{},
		cleared: map[string]bool{},
		settled: map[string]map[string]bool{},
		skipped: map[string]bool{},
	}

	for {
		left, progressed := r.pass(ctx, p)

		if ctx.Err() != nil {
			return context.Cause(ctx)
		}

		if progressed {
			progress = time.Now()
		}

		if len(left) == 0 {
			if err := r.record.Delete(ctx); err != nil {
				return err
			}

			r.logger.InfoContext(ctx, "cleared every zone this cluster may have touched")

			return nil
		}

		if time.Since(progress) >= r.limit {
			for _, l := range left {
				r.logger.LogAttrs(ctx, slog.LevelWarn, "giving up on something left", l.Attrs()...)
			}

			return errors.Join(fmt.Errorf("%w: %s", ErrLeft, describe(left)), r.record.Delete(ctx))
		}

		r.logger.DebugContext(ctx, "something is left; trying again after the poll", slog.Int("left", len(left)),
			slog.Duration("poll", r.poll))

		select {
		case <-time.After(r.poll):
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// passes is what one run's passes share, by zone name: the zones covered so far, which stay covered until a pass
// clears them, whatever the record and the listing say meanwhile; the zones cleared, which later passes skip; each
// zone's settled hostnames, which later passes don't read again; and the zones listed for clearing logged as skipped.
type passes struct {
	covered map[string]bool
	cleared map[string]bool
	settled map[string]map[string]bool
	skipped map[string]bool
}

// pass lists the zones and reads the bundle, the record and the routes, then clears each covered zone not cleared yet.
// A failed listing or read writes nothing. A recorded zone the token doesn't list is left.
func (r *runner) pass(ctx context.Context, p *passes) ([]Left, bool) {
	listed, err := r.zones.List(ctx)
	if err != nil {
		return []Left{{Reason: ReasonZoneListingFailed, Err: err}}, false
	}

	bundle, bundleErr := r.state.Bundle(ctx)
	recorded, recordErr := r.record.Load(ctx)
	desired, desiredErr := r.state.Desired(ctx)

	if err = errors.Join(bundleErr, recordErr, desiredErr); err != nil {
		return []Left{{Reason: ReasonClusterUnreadable, Err: err}}, false
	}

	var (
		left       []Left
		progressed bool
	)

	policy := leaves.Policy{Name: r.name, Bundle: bundle}

	for name, zone := range r.covered(ctx, p, listed, recorded) {
		if ctx.Err() != nil || p.cleared[name] {
			continue
		}

		if zone == nil {
			left = append(left, Left{Zone: name, Reason: ReasonZoneNotListed})

			continue
		}

		out := Clear(ctx, Zone{
			Zone:       *zone,
			Served:     Served(desired, name),
			Settled:    p.settled[name],
			Policy:     policy,
			Cloudflare: r.cloudflare,
			Record:     r.record,
			Logger:     r.logger,
		})

		p.settled[name] = out.Settled
		progressed = progressed || out.Progressed

		if len(out.Left) > 0 {
			left = append(left, out.Left...)

			continue
		}

		if ctx.Err() == nil {
			p.cleared[name] = true
			r.logger.InfoContext(ctx, "cleared zone", slog.String("zone", name))
		}
	}

	return left, progressed
}

// covered yields, by name, each zone the run covers with its listed zone, or nil for a recorded zone the token doesn't
// list: those the allowlist manages (every zone the token lists without one), those the record names and those listed
// for clearing, in this pass or an earlier one. A zone listed for clearing that the token doesn't list and the record
// doesn't name is logged as skipped once per run.
func (r *runner) covered(
	ctx context.Context,
	p *passes,
	listed []cloudflare.Zone,
	recorded map[string][]string,
) iter.Seq2[string, *cloudflare.Zone] {
	byName := map[string]cloudflare.Zone{}

	for _, zone := range listed {
		byName[zone.Name] = zone

		if r.zones.Managed(zone.Name) || r.zones.Clearing(zone.Name) {
			p.covered[zone.Name] = true
		}
	}

	for name := range recorded {
		p.covered[name] = true
	}

	for _, name := range r.clear {
		if _, ok := byName[name]; !ok && !p.covered[name] && !p.skipped[name] {
			p.skipped[name] = true
			r.logger.InfoContext(ctx, "skipped a zone listed for clearing that the token doesn't list",
				slog.String("zone", name))
		}
	}

	return func(yield func(string, *cloudflare.Zone) bool) {
		for _, name := range slices.Sorted(maps.Keys(p.covered)) {
			var zone *cloudflare.Zone

			if z, ok := byName[name]; ok {
				zone = &z
			}

			if !yield(name, zone) {
				return
			}
		}
	}
}

// describe names the first things left, with the count of the rest.
func describe(left []Left) string {
	named := make([]string, 0, min(len(left), maxNamed))

	for _, l := range left[:min(len(left), maxNamed)] {
		var what string

		switch {
		case l.Hostname != "":
			what = "hostname " + l.Hostname + " in " + l.Zone
		case l.Certificate != "":
			what = "leaf " + l.Certificate + " in " + l.Zone
		case l.Zone != "":
			what = "zone " + l.Zone
		default:
			what = "every zone"
		}

		named = append(named, what+" ("+l.Reason.String()+")")
	}

	if more := len(left) - len(named); more > 0 {
		named = append(named, fmt.Sprintf("%d more", more))
	}

	return strings.Join(named, "; ")
}
