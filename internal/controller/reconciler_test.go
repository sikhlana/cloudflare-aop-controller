package controller_test

import (
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves/leavestest"
)

func TestShardsAtOneHundred(t *testing.T) {
	w := newWorld(t).start()
	w.desire(hostnames("h", 150)...)

	w.reconcile()

	own := w.ownLeaves()
	require.Len(t, own, 2, "150 hostnames take two leaves")
	assert.Len(t, w.ops("upload"), 2)

	total := 0

	for _, id := range own {
		n := len(w.linksTo(id))
		assert.LessOrEqual(t, n, 100, "leaf %s", id)
		total += n
	}

	assert.Equal(t, 150, total)
}

func TestOneWritePerHostname(t *testing.T) {
	w := newWorld(t)
	leaf := w.addOwnLeaf(w.ca, start.Add(20*day))
	w.start()
	w.desire("a.example.com", "b.example.com", "c.example.com")

	w.reconcile()

	writes := w.ops("write")
	require.Len(t, writes, 3)

	for i, h := range []string{"a.example.com", "b.example.com", "c.example.com"} {
		assert.Equal(t, call{op: "write", hostname: h, cert: leaf}, writes[i])
	}
}

func TestNewHostnameGoesToTheFirstNonStaleLeafWithRoom(t *testing.T) {
	t.Run("only leaf with room", func(t *testing.T) {
		w := newWorld(t)
		existing := hostnames("a", 40)
		leaf := w.addOwnLeaf(w.ca, start.Add(20*day), existing...)
		w.desire(existing...)
		w.start()
		w.reconcile()
		w.forget()

		w.desire("new.example.com")
		w.reconcile()

		assert.Empty(t, w.ops("upload"))
		assert.Equal(t, []call{{op: "write", hostname: "new.example.com", cert: leaf}}, w.ops("write"))
	})

	t.Run("during a CA change", func(t *testing.T) {
		w := newWorld(t)
		staleHosts, currentHosts := hostnames("s", 10), hostnames("c", 40)
		w.addOwnLeaf(w.oldCA, start.Add(20*day), staleHosts...)
		current := w.addOwnLeaf(w.ca, start.Add(20*day), currentHosts...)
		w.desire(staleHosts...)
		w.desire(currentHosts...)
		w.desire("new.example.com")
		w.start()

		w.reconcile()

		assert.Empty(t, w.ops("upload"), "the current leaf has room")
		assert.Contains(t, w.ops("write"), call{op: "write", hostname: "new.example.com", cert: current})
	})
}

func TestSurplusLeaves(t *testing.T) {
	t.Run("an upload that timed out but succeeded", func(t *testing.T) {
		w := newWorld(t)
		first := w.addOwnLeaf(w.ca, start.Add(20*day))
		second := w.addOwnLeaf(w.ca, start.Add(20*day))
		w.desire("api.example.com")
		w.start()

		w.reconcile()

		assert.Equal(t, []call{{op: "write", hostname: "api.example.com", cert: first}}, w.ops("write"))
		assert.Equal(t, []call{{op: "delete", cert: second}}, w.ops("delete"))
		assert.Equal(t, []string{first}, w.ownLeaves())
	})

	t.Run("a rotation target is kept", func(t *testing.T) {
		w := newWorld(t)
		old := w.addOwnLeaf(w.oldCA, start.Add(20*day), "a.example.com", "b.example.com")
		target := w.addOwnLeaf(w.ca, start.Add(30*day))
		spare := w.addOwnLeaf(w.ca, start.Add(30*day))
		w.desire("a.example.com", "b.example.com")
		w.start()

		w.reconcile()

		assert.Empty(t, w.ops("upload"), "the target uploaded before the restart is used")
		assert.Equal(t, []call{{op: "delete", cert: spare}}, w.ops("delete"))
		assert.Equal(t, []string{"a.example.com", "b.example.com"}, w.linksTo(target))
		assert.Contains(t, w.ownLeaves(), old, "the old leaf waits for its links to go active")
	})
}

func TestFullZoneLeavesHostnamesPending(t *testing.T) {
	w := newWorld(t)

	for range 10 {
		w.addLeaf(w.sibling, "us-1", start.Add(25*day))
	}

	w.desire("new.example.com")
	w.start()

	w.reconcile()

	assert.Empty(t, w.changes(), "nothing uploaded, linked or deleted")
	assert.Equal(t, int64(1), w.gauge("cloudflare_aop.hostnames.pending"))

	full := w.eventsWith("ZoneFull")
	require.Len(t, full, 1)
	assert.Equal(t, "Gateway/edge/public", full[0].regarding)
	assert.Contains(t, full[0].note, zoneName)
}

// otherHosts link to another own leaf, fresh but with room for only one more hostname.
var otherHosts = hostnames("o", 99)

// renewalWorld is a zone whose own leaf a.example.com and b.example.com link to reaches the renewal point 3 minutes
// after the start, with otherHosts linked to another own leaf.
func renewalWorld(t *testing.T) (*world, string, string) {
	t.Helper()

	w := newWorld(t)
	old := w.addOwnLeaf(w.ca, start.Add(renewBefore+3*time.Minute), "a.example.com", "b.example.com")
	other := w.addOwnLeaf(w.ca, start.Add(25*day), otherHosts...)
	w.desire("a.example.com", "b.example.com")
	w.desire(otherHosts...)
	w.start()

	return w, old, other
}

func TestRenewalStartsAtTheRenewalPoint(t *testing.T) {
	w, _, _ := renewalWorld(t)

	res := w.reconcile()

	assert.Empty(t, w.changes())
	assert.Equal(t, 3*time.Minute, res.RequeueAfter, "the renewal point comes before the resync")

	w.advance(3 * time.Minute)
	w.forget()
	w.reconcile()

	require.Len(t, w.ops("upload"), 1, "the rotation starts at the renewal point, not the next resync")
}

func TestRotationCarriedAcrossReconciles(t *testing.T) {
	w, old, other := renewalWorld(t)
	w.advance(renewBefore)

	res := w.reconcile()

	uploads := w.ops("upload")
	require.Len(t, uploads, 1)
	target := uploads[0].cert
	assert.Equal(t, []string{"a.example.com", "b.example.com"}, w.linksTo(target), "repointed to the new leaf")
	assert.Contains(t, w.ownLeaves(), old, "the old leaf waits for its links to go active")
	assert.Equal(t, poll, res.RequeueAfter)

	w.advance(poll)
	w.forget()
	w.desire("new.example.com")
	w.reconcile()

	assert.Empty(t, w.ops("delete"), "nothing deleted while the repoints deploy")
	assert.Len(t, w.ops("write"), 1, "a new hostname is linked while the rotation waits")
	assert.Equal(t, "new.example.com", w.ops("write")[0].hostname)

	w.activate()
	w.advance(poll)
	w.forget()
	w.reconcile()

	assert.Equal(t, []call{{op: "delete", cert: old}}, w.ops("delete"))
	assert.Subset(t, w.linksTo(other), otherHosts, "other links untouched")
	assert.Empty(t, w.ops("write"))
}

func TestTimedOutRepointIsRewritten(t *testing.T) {
	w, old, _ := renewalWorld(t)
	w.advance(renewBefore)
	w.reconcile()

	require.Len(t, w.ops("upload"), 1)
	target := w.ops("upload")[0].cert

	w.setStatus("a.example.com", cloudflare.StatusDeploymentTimedOut)
	w.setStatus("b.example.com", cloudflare.StatusActive)
	w.advance(poll)
	w.forget()
	w.reconcile()

	assert.Equal(t, []call{{op: "write", hostname: "a.example.com", cert: target}}, w.ops("write"))
	assert.Empty(t, w.ops("delete"), "the rotation isn't done until the rewrite is active")

	w.activate()
	w.advance(poll)
	w.forget()
	w.reconcile()

	assert.Equal(t, []call{{op: "delete", cert: old}}, w.ops("delete"))
}

func TestCAChangeRotatesOneStaleLeafAtATime(t *testing.T) {
	w := newWorld(t)
	first, second := hostnames("f", 60), hostnames("s", 60)
	oldFirst := w.addOwnLeaf(w.oldCA, start.Add(15*day), first...)
	oldSecond := w.addOwnLeaf(w.oldCA, start.Add(20*day), second...)
	w.desire(first...)
	w.desire(second...)
	w.start()

	w.reconcile()

	require.Len(t, w.ops("upload"), 1, "one rotation at a time")
	assert.Len(t, w.linksTo(oldSecond), 60, "the second leaf waits its turn")
	assert.Equal(t, int64(2), w.gauge("cloudflare_aop.leaves.previous_ca"))

	w.activate()
	w.advance(poll)
	w.forget()
	w.reconcile()

	deleteFirst := w.index(call{op: "delete", cert: oldFirst})
	require.GreaterOrEqual(t, deleteFirst, 0)

	uploads := w.ops("upload")
	require.Len(t, uploads, 1, "the second rotation needs a leaf with room for its 60 hostnames")
	assert.Less(t, deleteFirst, w.index(uploads[0]), "the second upload comes after the first old leaf is deleted")
	assert.Len(t, w.linksTo(uploads[0].cert), 60)

	w.activate()
	w.advance(poll)
	w.forget()
	w.reconcile()

	assert.Equal(t, []call{{op: "delete", cert: oldSecond}}, w.ops("delete"))
	assert.Equal(t, int64(1), w.gauge("cloudflare_aop.leaves.previous_ca"), "until a listing shows it gone")

	w.advance(poll)
	w.forget()
	w.reconcile()

	assert.Equal(t, []call{{op: "list"}}, w.calls, "the next reconcile lists the certificates once")
	assert.Equal(t, int64(0), w.gauge("cloudflare_aop.leaves.previous_ca"))
}

func TestLeavesDeletedOnlyWhenNothingPointsAtThem(t *testing.T) {
	t.Run("recorded hostname still linked", func(t *testing.T) {
		w := newWorld(t)
		leaf := w.addOwnLeaf(w.ca, start.Add(20*day), "old.example.com")
		w.start()

		w.reconcile()

		assert.Empty(t, w.ops("delete"), "old.example.com still points at the leaf")

		w.advance(recheck)
		w.forget()
		w.reconcile()

		void := w.index(call{op: "void", hostname: "old.example.com", cert: leaf})
		del := w.index(call{op: "delete", cert: leaf})

		require.GreaterOrEqual(t, void, 0)
		require.GreaterOrEqual(t, del, 0, "the shard emptied")
		assert.Less(t, void, del)
	})

	t.Run("sibling took the last hostname", func(t *testing.T) {
		w := newWorld(t)
		leaf := w.addOwnLeaf(w.ca, start.Add(20*day), "api.example.com")
		w.desire("api.example.com")
		w.start()
		w.reconcile()

		siblingLeaf := w.addLeaf(w.sibling, "us-1", start.Add(25*day), "api.example.com")
		w.advance(resync)
		w.forget()
		w.reconcile()

		assert.Empty(t, w.ops("write"), "the sibling's link is adopted")
		assert.Equal(t, []call{{op: "delete", cert: leaf}}, w.ops("delete"))
		assert.Contains(t, w.ops("remove"), call{op: "remove", hostname: "api.example.com"})
		assert.Equal(t, []string{"api.example.com"}, w.linksTo(siblingLeaf))
	})
}

func TestVoidsWaitForTheAdoptedRecheckInterval(t *testing.T) {
	t.Run("route removed", func(t *testing.T) {
		w := newWorld(t)
		leaf := w.addOwnLeaf(w.ca, start.Add(20*day), "old.example.com", "api.example.com")
		w.desire("old.example.com", "api.example.com")
		w.start()
		w.reconcile()

		w.undesire("old.example.com")
		w.forget()
		res := w.reconcile()

		assert.Empty(t, w.changes())
		assert.Equal(t, recheck, res.RequeueAfter, "the void is due one re-check interval later")

		w.advance(recheck / 2)
		w.forget()
		w.reconcile()
		assert.Empty(t, w.changes())

		w.advance(recheck / 2)
		w.forget()
		w.reconcile()

		assert.Equal(t, []call{
			{op: "void", hostname: "old.example.com", cert: leaf},
			{op: "remove", hostname: "old.example.com"},
		}, w.changes())
	})

	t.Run("route replaced", func(t *testing.T) {
		w := newWorld(t)
		w.addOwnLeaf(w.ca, start.Add(20*day), "api.example.com")
		w.desire("api.example.com")
		w.start()
		w.reconcile()
		w.forget()

		w.undesire("api.example.com")
		w.reconcile()
		w.advance(10 * time.Second)
		w.desire("api.example.com")
		w.reconcile()
		w.advance(recheck)
		w.reconcile()

		assert.Empty(t, w.changes(), "no link write for a route recreated within the interval")
	})
}

func TestNoWritesWithAMissingBundle(t *testing.T) {
	t.Run("from the start", func(t *testing.T) {
		w := newWorld(t)
		w.bundleErr = fmt.Errorf("reading the trust bundle: %w", errBoom)
		w.desire("new.example.com")
		w.start()

		res := w.reconcile()
		w.reconcile()

		assert.Empty(t, w.calls, "no Cloudflare call or record change")
		assert.Zero(t, res.RequeueAfter, "the bundle ConfigMap's watch starts work once it appears")
		assert.Len(t, w.eventsWith("TrustBundleUnreadable"), 1, "reported once until it changes")
		assert.Empty(t, w.metrics(), "no metrics recorded")
	})

	t.Run("during a CA change", func(t *testing.T) {
		w := newWorld(t)
		w.addOwnLeaf(w.oldCA, start.Add(20*day), "a.example.com")
		w.desire("a.example.com")
		w.start()
		w.reconcile()
		require.Equal(t, int64(1), w.gauge("cloudflare_aop.leaves.previous_ca"))

		w.bundleErr = leaves.ErrEmptyBundle
		w.activate()
		w.advance(resync)
		w.forget()
		w.reconcile()

		assert.Empty(t, w.calls, "nothing rotated or deleted")
		assert.Equal(t, int64(1), w.gauge("cloudflare_aop.leaves.previous_ca"), "the metric keeps its last value")
	})
}

func TestRecordLoadAndFullResyncOnBecomingLeader(t *testing.T) {
	w := newWorld(t)
	w.addOwnLeaf(w.ca, start.Add(20*day), "old.example.com", "api.example.com")
	w.desire("api.example.com")
	w.start()

	w.reconcile()

	assert.Equal(t, 1, w.loads)
	assert.Len(t, w.ops("list"), 1)
	assert.ElementsMatch(t, []call{
		{op: "read", hostname: "api.example.com"},
		{op: "read", hostname: "old.example.com"},
	}, w.ops("read"), "every desired and recorded hostname is read")

	w.advance(time.Second)
	w.forget()
	w.reconcile()

	assert.Equal(t, 1, w.loads, "loaded once per leadership")
	assert.Empty(t, w.calls, "nothing changed and nothing is due")

	w.start()
	w.reconcile()

	assert.Equal(t, 2, w.loads, "a new leader loads the record again")
	assert.Len(t, w.ops("list"), 1, "and resyncs")
}

func TestNoChangeAfterAFailedCall(t *testing.T) {
	tests := []struct {
		name  string
		setup func(w *world)
		fail  call
	}{
		{
			name: "listing certificates",
			fail: call{op: "list"},
		},
		{
			name: "reading a hostname",
			fail: call{op: "read", hostname: "a.example.com"},
		},
		{
			name: "uploading a leaf",
			fail: call{op: "upload"},
		},
		{
			name:  "writing the record",
			setup: keepLeaf,
			fail:  call{op: "add", hostname: "a.example.com"},
		},
		{
			name:  "writing a link",
			setup: keepLeaf,
			fail:  call{op: "write", hostname: "a.example.com"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t)

			if tt.setup != nil {
				tt.setup(w)
			}

			w.start()
			w.reconcile()
			w.forget()

			w.desire("a.example.com", "b.example.com")
			w.advance(resync)
			w.fail = func(c call) error {
				if c.op == tt.fail.op && c.hostname == tt.fail.hostname {
					return errBoom
				}

				return nil
			}

			require.ErrorIs(t, w.reconcileErr(), errBoom)

			failed := slices.IndexFunc(w.calls, func(c call) bool { return strings.HasSuffix(c.op, " failed") })
			require.GreaterOrEqual(t, failed, 0, "the scripted call was made")
			assert.Equal(t, failed, len(w.calls)-1, "no call after the failed one: %v", w.calls)
			assert.Empty(t, w.ops("write"), "no hostname linked")
		})
	}
}

// keepLeaf adds an own leaf that keep.example.com, desired, links to, so it has room for more.
func keepLeaf(w *world) {
	w.addOwnLeaf(w.ca, start.Add(20*day), "keep.example.com")
	w.desire("keep.example.com")
}

func TestTokenThatCantWriteIsReported(t *testing.T) {
	w := newWorld(t)
	w.desire("a.example.com")
	w.fail = func(c call) error {
		if c.op == "upload" {
			return &cloudflare.Error{Op: "upload certificate", StatusCode: http.StatusForbidden}
		}

		return nil
	}
	w.start()

	require.Error(t, w.reconcileErr())

	assert.Empty(t, w.ops("write"), "no partial change")
	assert.Empty(t, w.ops("delete"))

	refused := w.eventsWith("TokenCannotWrite")
	require.Len(t, refused, 1)
	assert.Equal(t, "Gateway/edge/public", refused[0].regarding)
	assert.Contains(t, refused[0].note, zoneName)
}

func TestMetricsAreBoundedWithFiveHundredHostnames(t *testing.T) {
	w := newWorld(t)
	w.desire(hostnames("h", 500)...)
	w.start()

	w.reconcile()

	allowed := []attribute.Key{"zone", "operation", "outcome"}
	series := 0

	for name, data := range w.metrics() {
		for _, d := range data {
			for _, set := range attributeSets(d) {
				series++

				for _, kv := range set.ToSlice() {
					assert.Contains(t, allowed, kv.Key, "%s carries %s", name, kv.Key)

					if kv.Key == "zone" {
						assert.Equal(t, zoneName, kv.Value.AsString(), name)
					}
				}
			}
		}
	}

	assert.Less(t, series, 30, "a handful of series, none per hostname")
	assert.Equal(t, int64(500), w.gauge("cloudflare_aop.hostnames.desired"))
}

func TestDecisionLogs(t *testing.T) {
	w := newWorld(t)
	w.addOwnLeaf(w.ca, start.Add(20*day))
	w.desire("api.example.com")
	w.start()

	w.reconcile()

	infos := w.logLines(slog.LevelInfo)
	require.Len(t, infos, 1, "one line for the claim: %v", infos)
	assert.Contains(t, infos[0]["msg"], "claim")
	assert.Equal(t, zoneName, infos[0]["zone"])
	assert.Equal(t, "api.example.com", infos[0]["hostname"])

	w.activate()

	for range 3 {
		w.advance(poll)
		w.forget()
		w.reconcile()

		assert.Empty(t, w.logLines(slog.LevelInfo), "nothing at Info for a reconcile that changes nothing")
	}
}

func TestExpiringCAIsReportedWithoutARotationLoop(t *testing.T) {
	w := newWorld(t)
	w.ca = leavestest.NewCA(t, "eu-1 b", start.Add(8*day))
	w.bundle = []leavestest.CA{w.ca, w.sibling}
	w.desire("a.example.com")
	w.start()

	w.reconcile()

	require.Len(t, w.ops("upload"), 1, "new hostnames are still linked, on a leaf capped at the CA's expiry")
	require.Len(t, w.ops("write"), 1)
	assert.Len(t, w.eventsWith("CAExpiring"), 1)

	w.activate()

	for range 3 {
		w.advance(resync)
		w.forget()
		res := w.reconcile()

		assert.Empty(t, w.changes(), "no rotation for time while the CA expires first")
		assert.Positive(t, res.RequeueAfter)
		assert.Empty(t, w.eventsWith("CAExpiring"), "reported once")
	}
}

func TestUnmanagedRecordedZoneIsReportedOnce(t *testing.T) {
	w := newWorld(t)
	w.allowlist = []string{zoneName}
	w.recordOne("example.org", "shop.example.org")
	w.start()

	w.reconcile()
	w.advance(resync)
	w.reconcile()

	var reports int

	for _, line := range w.logLines(slog.LevelWarn) {
		if line["zone"] == "example.org" {
			reports++
		}
	}

	assert.Equal(t, 1, reports, "reported once when the record loads")
	assert.Equal(t, map[string]bool{"shop.example.org": true}, w.record["example.org"], "its entries stay")

	for _, c := range w.calls {
		assert.NotEqual(t, "shop.example.org", c.hostname, "no call in the unmanaged zone")
	}
}

// attributeSets returns the attribute set of every data point in an aggregation.
func attributeSets(data metricdata.Aggregation) []attribute.Set {
	var out []attribute.Set

	switch d := data.(type) {
	case metricdata.Gauge[int64]:
		for _, dp := range d.DataPoints {
			out = append(out, dp.Attributes)
		}
	case metricdata.Gauge[float64]:
		for _, dp := range d.DataPoints {
			out = append(out, dp.Attributes)
		}
	case metricdata.Sum[int64]:
		for _, dp := range d.DataPoints {
			out = append(out, dp.Attributes)
		}
	case metricdata.Histogram[float64]:
		for _, dp := range d.DataPoints {
			out = append(out, dp.Attributes)
		}
	}

	return out
}
