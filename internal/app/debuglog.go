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

	// reconcilerErrorMessage is what controller-runtime logs for each failed reconcile, retries included.
	reconcilerErrorMessage = "Reconciler error"

	// filterOrder is pkg log's band for samplers and filters, ahead of attribute injectors.
	filterOrder = 100
)

// debugRecordsParams is what newDebugRecords takes from the graph.
type debugRecordsParams struct {
	fx.In

	// Debug is the same switch log.New reads, from log.WithDebug.
	Debug bool `name:"log:debug" optional:"true"`
}

// debugRecords lowers two controller-runtime records from Error to Debug: passed on at Debug when debug logging is on,
// dropped otherwise, since a middleware sees records that already passed the logger's level. One is its report of the
// lease the leader releases on every clean stop; a lease lost while running still ends the run, which kernelrun logs
// at Error. The other is "Reconciler error", logged for every failed zone reconcile and every retry, beside the
// controller's own Warn line for the same failure. Every other record passes unchanged.
type debugRecords struct {
	debug bool
}

func newDebugRecords(p debugRecordsParams) debugRecords {
	return debugRecords{debug: p.Debug}
}

// Handle lowers the two records and passes every other record on as it is.
func (d debugRecords) Handle(
	ctx context.Context,
	r slog.Record,
	next func(context.Context, slog.Record) error,
) error {
	if r.Level != slog.LevelError || !lowered(r) {
		return next(ctx, r)
	}

	if !d.debug {
		return nil
	}

	r.Level = slog.LevelDebug

	return next(ctx, r)
}

// Order places it with the filters, so a dropped record costs nothing further.
func (debugRecords) Order() int {
	return filterOrder
}

// lowered reports whether r is one of the records debugRecords lowers.
func lowered(r slog.Record) bool {
	switch r.Message {
	case reconcilerErrorMessage:
		return true
	case stopSequenceMessage:
		return carriesLeaseReleased(r)
	default:
		return false
	}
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
