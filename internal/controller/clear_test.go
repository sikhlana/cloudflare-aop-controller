package controller_test

import (
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
)

// newClearingWorld returns a world whose zone is listed for clearing and holds an own leaf linked to two recorded
// hostnames.
func newClearingWorld(t *testing.T) (*world, string) {
	t.Helper()

	w := newWorld(t)
	w.clearZones = []string{zoneName}
	own := w.addOwnLeaf(w.ca, start.Add(20*day), "a.example.com", "b.example.com")

	return w, own
}

// TestSkippedInAZoneListedForClearing reports a hostname whose zone is listed for clearing on its route, naming the
// zone.
func TestSkippedInAZoneListedForClearing(t *testing.T) {
	w := newWorld(t)
	w.skipped = []discovery.Skipped{{
		Hostname: "api.example.org", Reason: discovery.ReasonZoneClearing, Zone: "example.org", Route: webRoute,
	}}
	w.start()

	_, err := w.rec.Reconcile(t.Context(), cloudflare.Zone{})
	require.NoError(t, err)

	skipped := w.eventsWith("HostnameSkipped")
	require.Len(t, skipped, 1)
	assert.Equal(t, "HTTPRoute/shop/web", skipped[0].regarding)
	assert.Equal(t, "hostname api.example.org can't be linked: its zone example.org is listed for clearing",
		skipped[0].note)
}

// TestListedZoneIsCleared voids the zone's own links at once, without the undesired wait, forgets them, deletes the
// own leaf and logs the zone cleared once, then makes no further call there.
func TestListedZoneIsCleared(t *testing.T) {
	w, own := newClearingWorld(t)
	w.start()

	res := w.reconcile()

	assert.Equal(t, []call{
		{op: "list"},
		{op: "read", hostname: "a.example.com"},
		{op: "void", hostname: "a.example.com", cert: own},
		{op: "read", hostname: "b.example.com"},
		{op: "void", hostname: "b.example.com", cert: own},
		{op: "delete", cert: own},
		{op: "remove", hostname: "a.example.com"},
		{op: "remove", hostname: "b.example.com"},
	}, w.calls, "forgotten once no own leaf is left")
	assert.Empty(t, w.record[zoneName])
	assert.Zero(t, res.RequeueAfter, "nothing left, so no requeue")

	cleared := 0

	for _, line := range w.logLines(slog.LevelInfo) {
		if line["msg"] == "cleared zone" && line["zone"] == zoneName {
			cleared++
		}
	}

	assert.Equal(t, 1, cleared)

	w.forget()
	w.advance(resync)
	assert.Zero(t, w.reconcile().RequeueAfter)
	assert.Empty(t, w.calls, "a cleared zone gets no further call while this replica leads")
	assert.Empty(t, w.logLines(slog.LevelInfo))
	assert.False(t, w.hasSeries("cloudflare_aop.hostnames.desired"), "no per-zone gauge for a listed zone")
}

// TestListedZoneIsClearedWithoutACA clears with the CA Secret missing: clearing mints nothing.
func TestListedZoneIsClearedWithoutACA(t *testing.T) {
	w, _ := newClearingWorld(t)
	w.caErr = errBoom
	w.start()

	w.reconcile()

	assert.Empty(t, w.links)
	assert.Empty(t, w.ownLeaves())
	assert.Empty(t, w.eventsWith("CAUnusable"), "a listed zone's clearing doesn't report on minting")
}

// TestListedZoneWithoutABundle makes no call in a listed zone while the trust bundle can't be read, since ownership
// is decided against it, and comes back at the resync: the bundle's watch doesn't enqueue a listed zone.
func TestListedZoneWithoutABundle(t *testing.T) {
	w, _ := newClearingWorld(t)
	w.bundleErr = errBoom
	w.start()

	assert.Equal(t, resync, w.reconcile().RequeueAfter)
	assert.Empty(t, w.calls)
	assert.Len(t, w.record[zoneName], 2)
}

// TestListedZoneComesBackAfterARefusedDelete asks to come back after the activation poll when a delete fails, as
// Cloudflare refuses one while a void settles, and clears the zone then.
func TestListedZoneComesBackAfterARefusedDelete(t *testing.T) {
	w, own := newClearingWorld(t)
	w.fail = func(c call) error {
		if c.op == "delete" {
			return errBoom
		}

		return nil
	}
	w.start()

	res := w.reconcile()
	assert.Equal(t, poll, res.RequeueAfter)
	assert.Equal(t, []string{own}, w.ownLeaves())
	assert.Len(t, w.record[zoneName], 2, "voided, and kept recorded while the leaf is left")

	w.fail = nil
	w.forget()

	assert.Zero(t, w.reconcile().RequeueAfter)
	assert.Equal(t, []call{
		{op: "list"},
		{op: "delete", cert: own},
		{op: "remove", hostname: "a.example.com"},
		{op: "remove", hostname: "b.example.com"},
	}, w.calls, "the voided hostnames aren't read again, and are forgotten once the leaf is deleted")
}

// TestListedZoneRequeuedClearingIsPeriodic clears a listed zone first on the change-driven lane, then, requeued after a
// refused delete, on the periodic lane, without reading again a served hostname the first clearing read pointing at no
// own leaf.
func TestListedZoneRequeuedClearingIsPeriodic(t *testing.T) {
	w, own := newClearingWorld(t)
	w.addLeaf(w.sibling, "us-1", start.Add(20*day), "shop.example.com")
	w.skipped = []discovery.Skipped{{
		Hostname: "shop.example.com", Reason: discovery.ReasonZoneClearing, Zone: zoneName, Route: webRoute,
	}}
	w.fail = func(c call) error {
		if c.op == "delete" {
			return errBoom
		}

		return nil
	}
	w.start()

	require.Equal(t, poll, w.reconcile().RequeueAfter)
	assert.Contains(t, w.calls, call{op: "read", hostname: "shop.example.com"})
	assert.Empty(t, w.periodic, "the zone's first clearing this leadership is change-driven")

	w.fail = nil
	w.forget()

	assert.Zero(t, w.reconcile().RequeueAfter)
	assert.Equal(t, []call{
		{op: "list"},
		{op: "delete", cert: own},
		{op: "remove", hostname: "a.example.com"},
		{op: "remove", hostname: "b.example.com"},
	}, w.calls, "no read of the hostnames the first clearing settled")
	assert.Equal(t, []call{{op: "list"}, {op: "delete", cert: own}}, w.periodic,
		"a requeued clearing's Cloudflare calls are periodic")
}

// TestListedZoneCutShortIsntCleared ends the leader's context part-way through a clearing, as a shutdown or a lost lease
// does: the reconcile fails with the context's error and the zone isn't logged cleared, and a later clearing finishes.
func TestListedZoneCutShortIsntCleared(t *testing.T) {
	w, _ := newClearingWorld(t)
	ctx, cancel := context.WithCancel(t.Context())
	w.fail = func(c call) error {
		if c.op == "read" && c.hostname == "a.example.com" {
			cancel()
		}

		return nil
	}
	w.start()

	_, err := w.rec.Reconcile(ctx, zone)
	require.ErrorIs(t, err, context.Canceled)
	assert.Len(t, w.record[zoneName], 2, "nothing forgotten")

	for _, line := range w.logLines(slog.LevelInfo) {
		assert.NotEqual(t, "cleared zone", line["msg"], "a clearing cut short isn't a cleared zone")
	}

	w.fail = nil

	assert.Zero(t, w.reconcile().RequeueAfter)
	assert.Empty(t, w.record[zoneName])
	assert.Empty(t, w.ownLeaves())
}

// TestListedZoneWithNothingLeftIsCleared lists for clearing a zone that holds nothing of this cluster's, where a served
// hostname the record doesn't name keeps failing its read: the zone is cleared, as the cleanup command takes it, with
// the failure logged at Warn, and gets no further call.
func TestListedZoneWithNothingLeftIsCleared(t *testing.T) {
	w := newWorld(t)
	w.clearZones = []string{zoneName}
	w.skipped = []discovery.Skipped{{
		Hostname: "h.example.com", Reason: discovery.ReasonZoneClearing, Zone: zoneName, Route: webRoute,
	}}
	w.fail = func(c call) error {
		if c.op == "read" && c.hostname == "h.example.com" {
			return errBoom
		}

		return nil
	}
	w.start()

	res, err := w.rec.Reconcile(t.Context(), zone)
	require.NoError(t, err, "nothing of this cluster's is left in the zone")
	assert.Zero(t, res.RequeueAfter)

	var cleared, warned bool

	for _, line := range w.logLines(slog.LevelInfo) {
		switch {
		case line["msg"] == "cleared zone" && line["zone"] == zoneName:
			cleared = true
		case line["level"] == "WARN" && line["zone"] == zoneName && line["error"] != nil:
			warned = true
		}
	}

	assert.True(t, cleared, "the zone is logged cleared")
	assert.True(t, warned, "the failed read is logged at Warn")

	w.forget()
	w.reconcile()
	assert.Empty(t, w.calls, "a cleared zone gets no further call")
}

// TestListedZoneStuckDeleteComesBackAtTheResync fails every delete of a listed zone's own leaf, with nothing to void:
// a clearing that made no progress comes back at the resync, not every poll, and what's left is logged at Warn once,
// with its zone, reason and error, however many clearings leave it.
func TestListedZoneStuckDeleteComesBackAtTheResync(t *testing.T) {
	w := newWorld(t)
	w.clearZones = []string{zoneName}
	own := w.addOwnLeaf(w.ca, start.Add(20*day))
	w.fail = func(c call) error {
		if c.op == "delete" {
			return errBoom
		}

		return nil
	}
	w.start()

	for range 3 {
		res := w.reconcile()
		assert.Equal(t, resync, res.RequeueAfter, "nothing progressed, so not after the poll")
		w.advance(res.RequeueAfter)
	}

	var left []map[string]any

	for _, line := range w.logLines(slog.LevelWarn) {
		if line["msg"] == "left in a zone listed for clearing" {
			left = append(left, line)
		}
	}

	require.Len(t, left, 1, "logged once per leadership")
	assert.Equal(t, zoneName, left[0]["zone"])
	assert.Equal(t, own, left[0]["certificate_id"])
	assert.Equal(t, "leaf still linked, or its delete failed", left[0]["reason"])
	assert.Equal(t, errBoom.Error(), left[0]["error"])
}

// TestListedZoneComesBackAtTheResync asks to come back at the resync interval while something is left that no failed
// call explains: here, a leaf linked to a hostname whose read shows no certificate to tell it by.
func TestListedZoneComesBackAtTheResync(t *testing.T) {
	w, own := newClearingWorld(t)

	l := w.links["a.example.com"]
	l.CertificatePEM = ""
	w.links["a.example.com"] = l

	w.start()

	res := w.reconcile()
	assert.Equal(t, resync, res.RequeueAfter)
	assert.Equal(t, []string{own}, w.ownLeaves(), "a hostname still points at it")
}

// TestListedZoneFailedCallFailsTheReconcile returns a failed read for the workqueue's backoff, keeping the hostname
// recorded.
func TestListedZoneFailedCallFailsTheReconcile(t *testing.T) {
	w, own := newClearingWorld(t)
	w.fail = func(c call) error {
		if c.op == "read" && c.hostname == "a.example.com" {
			return errBoom
		}

		return nil
	}
	w.start()

	require.ErrorIs(t, w.reconcileErr(), errBoom)
	assert.True(t, w.record[zoneName]["a.example.com"])
	assert.Contains(t, w.calls, call{op: "void", hostname: "b.example.com", cert: own}, "the rest went on")
	assert.Equal(t, []string{own}, w.ownLeaves(), "no leaf deleted after a failed read")
}

// TestListedZoneCallsCountedUnderTheZone counts a listed zone's calls in cloudflare_aop_api_calls_total under the zone.
func TestListedZoneCallsCountedUnderTheZone(t *testing.T) {
	w, _ := newClearingWorld(t)
	w.start()

	w.reconcile()

	counts := map[string]int64{}

	for _, data := range w.metrics()["cloudflare_aop.api.calls"] {
		sum, ok := data.(metricdata.Sum[int64])
		require.True(t, ok)

		for _, dp := range sum.DataPoints {
			if z, _ := dp.Attributes.Value("zone"); z.AsString() == zoneName {
				op, _ := dp.Attributes.Value("operation")
				counts[op.AsString()] += dp.Value
			}
		}
	}

	assert.Equal(t, map[string]int64{
		"list_certificates": 1, "read_hostname": 2, "write_hostname": 2, "delete": 1,
	}, counts)
}

// TestListedZoneLeftOutOfTheRecordWarning leaves a recorded zone listed for clearing out of the warning about recorded
// zones off the allowlist: it's cleared, not left as it is.
func TestListedZoneLeftOutOfTheRecordWarning(t *testing.T) {
	w, _ := newClearingWorld(t)
	w.allowlist = []string{"example.net"}
	w.start()

	w.reconcile()

	for _, line := range w.logLines(slog.LevelWarn) {
		assert.NotEqual(t, zoneName, line["zone"], "%v", line)
	}
}
