package app

import (
	"context"
	"log/slog"

	"go.uber.org/fx"
)

const (
	// stopSequenceMessage is what controller-runtime's manager logs for an error that arrives after it began stopping.
	stopSequenceMessage = "error received after stop sequence was engaged"

	// leaseReleased is that error when the leader released its lease on a clean stop: client-go reports the release
	// to the manager as a lost lease.
	leaseReleased = "leader election lost"

	// filterOrder is pkg log's band for samplers and filters, ahead of attribute injectors.
	filterOrder = 100
)

// leaseReleaseLogParams is what newLeaseReleaseLog takes from the graph.
type leaseReleaseLogParams struct {
	fx.In

	// Debug is the same switch log.New reads, from log.WithDebug.
	Debug bool `name:"log:debug" optional:"true"`
}

// leaseReleaseLog lowers controller-runtime's report of the lease the leader releases on every clean stop from Error
// to Debug: passed on at Debug when debug logging is on, dropped otherwise, since a middleware sees records that
// already passed the logger's level. Every other record, a lease lost while running included, passes unchanged; a real
// loss ends the run, which kernelrun logs at Error.
type leaseReleaseLog struct {
	debug bool
}

func newLeaseReleaseLog(p leaseReleaseLogParams) leaseReleaseLog {
	return leaseReleaseLog{debug: p.Debug}
}

// Handle lowers the clean-stop lease record and passes every other record on as it is.
func (l leaseReleaseLog) Handle(
	ctx context.Context,
	r slog.Record,
	next func(context.Context, slog.Record) error,
) error {
	if r.Level != slog.LevelError || r.Message != stopSequenceMessage || !carriesLeaseReleased(r) {
		return next(ctx, r)
	}

	if !l.debug {
		return nil
	}

	r.Level = slog.LevelDebug

	return next(ctx, r)
}

// Order places it with the filters, so a dropped record costs nothing further.
func (leaseReleaseLog) Order() int {
	return filterOrder
}

// carriesLeaseReleased reports whether the record's err attribute, as logr's slog bridge writes an error, is the
// lease release.
func carriesLeaseReleased(r slog.Record) bool {
	var found bool

	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "err" {
			found = a.Value.Resolve().String() == leaseReleased

			return false
		}

		return true
	})

	return found
}
