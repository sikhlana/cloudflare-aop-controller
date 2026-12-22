package controller_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/controller"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves/leavestest"
)

// TestUnusableCAMintsNothing covers each way the CA can't mint: no leaf is uploaded, nothing is linked, and the
// opted-in Gateways get the CA Event once.
func TestUnusableCAMintsNothing(t *testing.T) {
	tests := map[string]func(w *world){
		"CA Secret missing": func(w *world) { w.caErr = fmt.Errorf("reading the CA Secret: %w", errBoom) },
		"key doesn't match": func(w *world) { w.caErr = fmt.Errorf("reading the CA Secret: %w", leaves.ErrKeyMismatch) },
		"CA outside the bundle": func(w *world) {
			w.bundle = []leavestest.CA{w.oldCA, w.sibling}
		},
		"expired CA": func(w *world) {
			w.ca = leavestest.NewCA(t, "eu-1 b", start.Add(-day))
			w.bundle = []leavestest.CA{w.ca, w.sibling}
		},
		"certificate isn't a CA": func(w *world) {
			w.ca = leavestest.NewNotCA(t, "eu-1 b", start.Add(365*day))
			w.bundle = []leavestest.CA{w.ca, w.sibling}
		},
	}

	for name, setup := range tests {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			setup(w)
			w.desire("a.example.com")
			w.start()

			w.reconcile()
			w.advance(resync)
			w.reconcile()

			assert.Empty(t, w.ops("upload"), "no leaf uploaded")
			assert.Empty(t, w.ops("write"), "nothing linked")

			reported := w.eventsWith("CAUnusable")
			require.Len(t, reported, 1, "reported once")
			assert.Equal(t, "Gateway/edge/public", reported[0].regarding)
		})
	}
}

// TestReadyReportedAgainForARecreatedRoute deletes a route that was reported ready and recreates it within the
// adopted re-check interval, its link kept: it's reported ready again.
func TestReadyReportedAgainForARecreatedRoute(t *testing.T) {
	w := newWorld(t)
	w.addOwnLeaf(w.ca, start.Add(20*day), "a.example.com")
	w.desire("a.example.com")
	w.start()

	w.reconcile()
	require.Len(t, w.eventsWith("HostnamesReady"), 1)

	w.undesire("a.example.com")
	w.advance(10 * time.Second)
	w.reconcile()
	w.desire("a.example.com")
	w.advance(10 * time.Second)
	w.reconcile()

	assert.Empty(t, w.ops("void"), "the link was kept")
	assert.Len(t, w.eventsWith("HostnamesReady"), 2, "the recreated route is reported ready again")
}

// TestDyingLeafIsNeverATargetOrDeletedAgain lists a surplus leaf the controller deleted as pending deletion, as
// Cloudflare does while it removes one: a new hostname goes elsewhere, and the leaf isn't deleted again.
func TestDyingLeafIsNeverATargetOrDeletedAgain(t *testing.T) {
	w := newWorld(t)
	w.slowDeletes = true
	surplus := w.addOwnLeaf(w.ca, start.Add(20*day))
	kept := w.addOwnLeaf(w.ca, start.Add(20*day), "keep.example.com")
	w.desire("keep.example.com")
	w.start()

	w.reconcile()
	require.Equal(t, []call{{op: "delete", cert: surplus}}, w.ops("delete"))

	w.advance(resync)
	w.forget()
	w.desire("new.example.com")
	w.reconcile()

	assert.Equal(t, []call{{op: "write", hostname: "new.example.com", cert: kept}}, w.ops("write"),
		"the new hostname goes to a leaf that isn't being deleted")
	assert.Empty(t, w.ops("delete"), "a leaf being deleted isn't deleted again")
}

// TestGaugesWithNothingToMeasureHaveNoSeries drops the earliest-expiry series once the zone has no own leaves, and the
// re-check cycle series once nothing is adopted, rather than keep reporting what no longer exists.
func TestGaugesWithNothingToMeasureHaveNoSeries(t *testing.T) {
	t.Run("earliest expiry", func(t *testing.T) {
		w := newWorld(t)
		w.addOwnLeaf(w.ca, start.Add(20*day), "a.example.com")
		w.desire("a.example.com")
		w.start()
		w.reconcile()

		_, ok := w.floatGauge("cloudflare_aop.leaves.earliest_expiry_timestamp")
		require.True(t, ok)

		w.undesire("a.example.com")
		w.reconcile()
		w.advance(recheck)
		w.reconcile()
		require.Empty(t, w.ownLeaves(), "the emptied leaf was deleted")

		_, ok = w.floatGauge("cloudflare_aop.leaves.earliest_expiry_timestamp")
		assert.False(t, ok, "no own leaves, no earliest expiry")
	})

	t.Run("re-check cycle", func(t *testing.T) {
		w := newWorld(t)
		siblingLeaf := w.addLeaf(w.sibling, "us-1", start.Add(25*day), "a.example.com")
		w.addOwnLeaf(w.ca, start.Add(20*day))
		w.desire("a.example.com")
		w.start()
		w.reconcile()
		w.advance(recheck)
		w.reconcile()

		cycle, ok := w.floatGauge("cloudflare_aop.adopted_recheck.cycle")
		require.True(t, ok)
		assert.InDelta(t, recheck.Seconds(), cycle, 0)

		delete(w.links, "a.example.com")
		w.advance(recheck)
		w.reconcile()
		require.NotEqual(t, siblingLeaf, w.links["a.example.com"].CertificateID, "claimed once unlinked")

		_, ok = w.floatGauge("cloudflare_aop.adopted_recheck.cycle")
		assert.False(t, ok, "nothing adopted, no cycle")
	})
}

// TestRecheckCycleShowsReadsThatDontFit re-reads an adopted link three intervals late, as a rate limit too low for the
// re-checks would: the cycle gauge shows how long the pass really took.
func TestRecheckCycleShowsReadsThatDontFit(t *testing.T) {
	w := newWorld(t)
	w.addLeaf(w.sibling, "us-1", start.Add(25*day), "a.example.com")
	w.desire("a.example.com")
	w.start()

	w.reconcile()
	w.advance(3 * recheck)
	w.reconcile()

	cycle, ok := w.floatGauge("cloudflare_aop.adopted_recheck.cycle")
	require.True(t, ok)
	assert.Greater(t, cycle, recheck.Seconds(), "longer than the interval")
}

// TestNoSlotForARotation needs a rotation in a zone holding ten certificates: nothing is uploaded or deleted, the old
// leaf stays linked, and the stalled rotation is reported.
func TestNoSlotForARotation(t *testing.T) {
	w := newWorld(t)

	for range 9 {
		w.addLeaf(w.sibling, "us-1", start.Add(25*day))
	}

	old := w.addOwnLeaf(w.oldCA, start.Add(20*day), "a.example.com")
	w.desire("a.example.com")
	w.start()

	w.reconcile()

	assert.Empty(t, w.changes(), "nothing uploaded, repointed or deleted")
	assert.Equal(t, []string{"a.example.com"}, w.linksTo(old), "the old leaf stays linked")

	stalled := w.eventsWith("ZoneFull")
	require.Len(t, stalled, 1)
	assert.Contains(t, stalled[0].note, "rotated")
}

// TestSiblingLeafNearExpiryIsClaimedNotDeleted claims a hostname linked to a sibling's leaf with less than half the
// renewal point left, and never deletes the sibling's leaf.
func TestSiblingLeafNearExpiryIsClaimedNotDeleted(t *testing.T) {
	w := newWorld(t)
	siblingLeaf := w.addLeaf(w.sibling, "us-1", start.Add(3*day), "api.example.com")
	w.desire("api.example.com")
	w.start()

	w.reconcile()

	own := w.ownLeaves()
	require.Len(t, own, 1)
	assert.Equal(t, []string{"api.example.com"}, w.linksTo(own[0]), "claimed")

	for _, c := range w.ops("delete") {
		assert.NotEqual(t, siblingLeaf, c.cert, "the sibling's leaf is never deleted")
	}
}

// TestNameWithoutATrustedSignatureIsReported finds a certificate naming this cluster that no CA in the bundle signed:
// it's reported once and left alone.
func TestNameWithoutATrustedSignatureIsReported(t *testing.T) {
	w := newWorld(t)
	rogue := leavestest.NewCA(t, "rogue", start.Add(365*day))
	impostor := w.addLeaf(rogue, clusterName, start.Add(20*day))
	w.start()

	w.reconcile()
	w.advance(resync)
	w.reconcile()

	var reports int

	for _, line := range w.logLines(slog.LevelWarn) {
		if line["certificate_id"] == impostor {
			reports++
		}
	}

	assert.Equal(t, 1, reports, "reported once")
	assert.Empty(t, w.changes(), "never voided or deleted")
}

// TestSkippedHostnamesReportedWithoutABundle reports a hostname discovery skipped even while the trust bundle can't be
// read, since that report needs no Cloudflare call.
func TestSkippedHostnamesReportedWithoutABundle(t *testing.T) {
	w := newWorld(t)
	w.bundleErr = leaves.ErrEmptyBundle
	w.skipped = []discovery.Skipped{{Hostname: "*.example.com", Reason: discovery.ReasonWildcard, Route: webRoute}}
	w.start()

	_, err := w.rec.Reconcile(t.Context(), cloudflare.Zone{})
	require.NoError(t, err)

	skipped := w.eventsWith("HostnameSkipped")
	require.Len(t, skipped, 1)
	assert.Equal(t, "HTTPRoute/shop/web", skipped[0].regarding)
	assert.Empty(t, w.calls, "no Cloudflare call")
}

// TestCertificatesBeingDeletedStillTakeASlot counts a certificate listed as pending deletion, or as deleted, toward the
// zone's ten: while Cloudflare lists it, it's taken to hold its slot.
func TestCertificatesBeingDeletedStillTakeASlot(t *testing.T) {
	for _, status := range []cloudflare.Status{cloudflare.StatusPendingDeletion, cloudflare.StatusDeleted} {
		t.Run(string(status), func(t *testing.T) {
			w := newWorld(t)

			for range 9 {
				w.addLeaf(w.sibling, "us-1", start.Add(25*day))
			}

			dying := w.addOwnLeaf(w.ca, start.Add(20*day))
			w.certs[len(w.certs)-1].Status = status
			w.desire("new.example.com")
			w.start()

			w.reconcile()

			assert.Empty(t, w.ops("upload"), "the zone is still full")
			assert.Empty(t, w.ops("write"))
			assert.NotContains(t, w.ops("delete"), call{op: "delete", cert: dying})
			assert.Len(t, w.eventsWith("ZoneFull"), 1)
		})
	}
}

// TestStaleZoneIsDropped reconciles a zone whose ID the zone list no longer holds, as after the zone was deleted and
// added again in Cloudflare: no call is made with the old ID, and it isn't requeued.
func TestStaleZoneIsDropped(t *testing.T) {
	w := newWorld(t)
	w.listed = []cloudflare.Zone{{ID: "zone-2", Name: zoneName}}
	w.desire("a.example.com")
	w.start()

	res := w.reconcile()

	assert.Empty(t, w.calls, "no call against the old ID")
	assert.Zero(t, res.RequeueAfter, "not requeued")
}

// TestZoneBackInTheListIsReconciledAgain drops a zone from one complete listing, as when the token briefly loses access
// to it, then lists it again with the same ID: the reconcile that found it stale ended its requeues, so the zone list
// sends it again, and its reconcile calls Cloudflare and asks to come back.
func TestZoneBackInTheListIsReconciledAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWorld(t)
		w.listed = []cloudflare.Zone{zone}
		w.desire("a.example.com")
		w.start()

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)

		go func() { done <- w.zones.Runnable(time.Hour).Start(ctx) }()

		t.Cleanup(func() {
			cancel()
			require.NoError(t, <-done)
		})

		// listing waits for the zone list's next complete listing and reconciles each zone it sends, as its channel
		// source enqueues them, returning their results.
		listing := func() []reconcile.Result {
			var results []reconcile.Result

			for {
				e := <-w.zones.Events()

				if e.Object == (cloudflare.Zone{}) {
					return results
				}

				res, err := w.rec.Reconcile(t.Context(), e.Object)
				require.NoError(t, err)

				results = append(results, res)
			}
		}

		results := listing()
		require.Len(t, results, 1, "the first listing sends the zone")
		require.Positive(t, results[0].RequeueAfter)
		w.activate()

		w.setListed()
		w.advance(time.Hour)
		w.forget()
		assert.Empty(t, listing(), "a listing without the zone sends nothing")

		res := w.reconcile()
		assert.Zero(t, res.RequeueAfter, "found stale when its requeue comes due, the zone's requeues end")
		assert.Empty(t, w.calls, "and nothing is called")

		w.setListed(zone)
		w.advance(time.Hour)

		results = listing()
		require.Len(t, results, 1, "back in the listing, the zone is sent again")
		assert.Positive(t, results[0].RequeueAfter, "and its requeues start again")
		assert.Contains(t, w.calls, call{op: "list"}, "its reconcile calls Cloudflare")
	})
}

// TestZoneDroppedAsStaleStartsAfresh drops a zone as stale and gets it back with the same ID: it starts afresh rather
// than from the view and failure it had, with a full first resync before any write, and a failure that recurs reported
// again.
func TestZoneDroppedAsStaleStartsAfresh(t *testing.T) {
	// dropAndRestore completes a listing without the zone, reconciles the zone as its requeue would, finding it stale,
	// then completes a listing holding it again.
	dropAndRestore := func(w *world) {
		w.setListed()
		w.listOnce(w.zones)

		res, err := w.rec.Reconcile(w.t.Context(), zone)
		require.NoError(w.t, err)
		require.Zero(w.t, res.RequeueAfter, "dropped as stale")

		w.setListed(zone)
		w.listOnce(w.zones)
	}

	t.Run("full first resync", func(t *testing.T) {
		w := newWorld(t)
		w.listed = []cloudflare.Zone{zone}
		w.addOwnLeaf(w.ca, start.Add(20*day), "a.example.com")
		w.desire("a.example.com")
		w.start()
		w.reconcile()

		dropAndRestore(w)
		w.desire("b.example.com")
		w.forget()
		w.reconcile()

		require.NotEmpty(t, w.calls)
		assert.Equal(t, call{op: "list"}, w.calls[0], "the certificates are listed first")

		firstWrite := slices.IndexFunc(w.calls, func(c call) bool { return c.op == "write" })
		require.Positive(t, firstWrite)

		for _, h := range []string{"a.example.com", "b.example.com"} {
			assert.Contains(t, w.calls[:firstWrite], call{op: "read", hostname: h}, "%s read before the first write", h)
		}
	})

	t.Run("failure reported again", func(t *testing.T) {
		w := newWorld(t)
		w.listed = []cloudflare.Zone{zone}
		w.desire("a.example.com")
		w.fail = func(c call) error {
			if c.op == "list" {
				return errBoom
			}

			return nil
		}
		w.start()

		require.Error(t, w.reconcileErr())
		require.Len(t, w.eventsWith("CloudflareError"), 1)

		dropAndRestore(w)
		require.Error(t, w.reconcileErr())

		assert.Len(t, w.eventsWith("CloudflareError"), 2, "the same failure, once the zone is back, is reported again")
	})
}

// TestZoneSetKeepsTheCurrentID replaces a zone sent again with a new ID, so the watches enqueue only the current one.
func TestZoneSetKeepsTheCurrentID(t *testing.T) {
	s := controller.NewZoneSet()
	readded := cloudflare.Zone{ID: "zone-2", Name: zoneName}
	other := cloudflare.Zone{ID: "zone-org", Name: "example.org"}

	s.Add(zone)
	s.Add(other)
	s.Add(readded)

	assert.Equal(t, []cloudflare.Zone{readded, other}, s.List())
}

// TestSkippedReportedForEveryDesiredSet reconciles the key that stands for no zone, enqueued by every watched change
// and every complete zone listing: it reports what discovery skipped and calls nothing, so the reports appear even when
// no zone is managed.
func TestSkippedReportedForEveryDesiredSet(t *testing.T) {
	w := newWorld(t)
	w.skipped = []discovery.Skipped{{Hostname: "shop.example.net", Reason: discovery.ReasonNoZone, Route: webRoute}}
	w.desire("a.example.com")
	w.start()

	res, err := w.rec.Reconcile(t.Context(), cloudflare.Zone{})
	require.NoError(t, err)

	skipped := w.eventsWith("HostnameSkipped")
	require.Len(t, skipped, 1)
	assert.Contains(t, skipped[0].note, "shop.example.net")
	assert.Empty(t, w.calls, "no Cloudflare or record call")
	assert.Zero(t, w.loads, "the record isn't loaded")
	assert.Zero(t, res.RequeueAfter)
}

// TestChangesGoBeforeAPeriodicPass gives a zone more due re-checks, or resync reads, than one reconcile makes: it reads
// some and comes back shortly, so a hostname that becomes desired meanwhile is read and linked before the rest.
func TestChangesGoBeforeAPeriodicPass(t *testing.T) {
	for _, pass := range []struct {
		name    string
		advance time.Duration
	}{
		{name: "adopted re-checks", advance: recheck},
		{name: "resync", advance: resync},
	} {
		t.Run(pass.name, func(t *testing.T) {
			w := newWorld(t)
			adopted := hostnames("s", 60)
			w.addLeaf(w.sibling, "us-1", start.Add(25*day), adopted...)
			w.addOwnLeaf(w.ca, start.Add(20*day), "keep.example.com")
			w.desire(adopted...)
			w.desire("keep.example.com")
			w.start()
			w.reconcile()

			w.advance(pass.advance)
			w.forget()
			res := w.reconcile()

			seen := w.ops("read")
			assert.Len(t, seen, 20, "one reconcile reads 20 hostnames of the pass")
			assert.Equal(t, time.Second, res.RequeueAfter, "and comes back shortly for the rest")

			w.forget()
			w.desire("new.example.com")
			w.reconcile()

			calls := w.calls
			require.NotEmpty(t, calls)
			assert.Equal(t, call{op: "read", hostname: "new.example.com"}, calls[0], "the new hostname is read first")
			assert.Less(t, slices.Index(calls, call{op: "write", hostname: "new.example.com", cert: w.ownLeaves()[0]}),
				slices.IndexFunc(calls, func(c call) bool { return c.op == "read" && c.hostname != "new.example.com" }),
				"and linked before the rest of the pass is read")

			for range 10 {
				w.advance(time.Second)
				w.reconcile()
			}

			seen = append(seen, w.ops("read")...)

			for _, h := range adopted {
				assert.Contains(t, seen, call{op: "read", hostname: h}, "the pass finishes")
			}
		})
	}
}

// TestOnlyTheNoZoneKeyReportsSkipped reports skipped hostnames from the no-zone key's reconcile alone, once per new
// skip: zone reconciles, which run concurrently on snapshots of their own, never do.
func TestOnlyTheNoZoneKeyReportsSkipped(t *testing.T) {
	w := newWorld(t)
	w.skipped = []discovery.Skipped{{Hostname: "shop.example.net", Reason: discovery.ReasonNoZone, Route: webRoute}}
	w.desire("a.example.com")
	w.start()

	w.reconcile()
	assert.Empty(t, w.eventsWith("HostnameSkipped"), "a zone reconcile reports no skipped hostname")

	for range 2 {
		_, err := w.rec.Reconcile(t.Context(), cloudflare.Zone{})
		require.NoError(t, err)
	}

	assert.Len(t, w.eventsWith("HostnameSkipped"), 1, "the no-zone reconcile reports it once")
}

// TestFirstResyncReadsEveryHostnameBeforeAnyWrite reads every desired and recorded hostname on a leader's first resync
// before writing any, so claims see how full each leaf is.
func TestFirstResyncReadsEveryHostnameBeforeAnyWrite(t *testing.T) {
	w := newWorld(t)
	w.addOwnLeaf(w.ca, start.Add(20*day), "old.example.com")
	w.desire(hostnames("n", 5)...)
	w.start()

	w.reconcile()

	firstWrite := slices.IndexFunc(w.calls, func(c call) bool { return c.op == "write" })
	require.Positive(t, firstWrite)

	read := map[string]bool{}

	for _, c := range w.calls[:firstWrite] {
		if c.op == "read" {
			read[c.hostname] = true
		}
	}

	for _, h := range append(hostnames("n", 5), "old.example.com") {
		assert.True(t, read[h], "%s read before the first write", h)
	}
}

// TestDroppedZoneLosesItsSeries drops a zone's earliest-expiry series once the zone list no longer holds it; and shows
// the earliest expiry counts only own leaves not being deleted, so a zone whose only own leaf is being deleted has none
// while the leaves gauge still counts it.
func TestDroppedZoneLosesItsSeries(t *testing.T) {
	t.Run("zone dropped from the list", func(t *testing.T) {
		w := newWorld(t)
		w.listed = []cloudflare.Zone{zone}
		w.addOwnLeaf(w.ca, start.Add(20*day), "a.example.com")
		w.desire("a.example.com")
		w.start()
		w.reconcile()

		_, ok := w.floatGauge("cloudflare_aop.leaves.earliest_expiry_timestamp")
		require.True(t, ok)

		w.listed = []cloudflare.Zone{}
		w.listOnce(w.zones)
		w.reconcile()

		_, ok = w.floatGauge("cloudflare_aop.leaves.earliest_expiry_timestamp")
		assert.False(t, ok, "a dropped zone has no series")

		for _, name := range []string{
			"cloudflare_aop.hostnames.desired", "cloudflare_aop.hostnames.linked", "cloudflare_aop.hostnames.pending",
			"cloudflare_aop.leaves", "cloudflare_aop.leaves.previous_ca", "cloudflare_aop.sibling_certificates.expired",
		} {
			assert.False(t, w.hasSeries(name), "a dropped zone has no %s series", name)
		}
	})

	t.Run("only own leaf being deleted", func(t *testing.T) {
		w := newWorld(t)
		w.addOwnLeaf(w.ca, start.Add(20*day))
		w.certs[0].Status = cloudflare.StatusPendingDeletion
		w.start()
		w.reconcile()

		assert.Equal(t, int64(1), w.gauge("cloudflare_aop.leaves"))

		_, ok := w.floatGauge("cloudflare_aop.leaves.earliest_expiry_timestamp")
		assert.False(t, ok, "a leaf being deleted has no expiry to watch")
	})
}

// TestDeletedLeafKeepsItsSlotUntilListed deletes a rotated-out leaf in a full zone mid CA change: Cloudflare lists it
// as being deleted for a while, so the next rotation uploads its target only once a listing, made each poll while the
// leaf is still being deleted, shows the slot free.
func TestDeletedLeafKeepsItsSlotUntilListed(t *testing.T) {
	for _, listingsWhileDeleting := range []int{0, 1} {
		t.Run(fmt.Sprintf("%d listings still show it", listingsWhileDeleting), func(t *testing.T) {
			w := newWorld(t)
			w.slowDeletes = true

			for range 7 {
				w.addLeaf(w.sibling, "us-1", start.Add(25*day))
			}

			first := w.addOwnLeaf(w.oldCA, start.Add(15*day), "a.example.com")
			full := hostnames("m", 100)
			w.addOwnLeaf(w.oldCA, start.Add(20*day), full...)
			w.addOwnLeaf(w.ca, start.Add(30*day))
			w.desire("a.example.com")
			w.desire(full...)
			w.start()

			w.reconcile()
			w.activate()
			w.advance(poll)
			w.forget()
			res := w.reconcile()

			require.Equal(t, []call{{op: "delete", cert: first}}, w.ops("delete"), "the rotated-out leaf is deleted")
			assert.Empty(t, w.ops("upload"), "its slot isn't free until a listing shows it gone")
			assert.Equal(t, poll, res.RequeueAfter, "a listing is due one poll later")

			for range listingsWhileDeleting {
				w.advance(poll)
				w.forget()
				res = w.reconcile()

				assert.Equal(t, []call{{op: "list"}}, w.calls, "listed again, still being deleted")
				assert.Equal(t, poll, res.RequeueAfter, "and again one poll later")
			}

			w.certs = slices.DeleteFunc(w.certs, func(c cloudflare.Certificate) bool { return c.ID == first })
			w.advance(poll)
			w.forget()
			w.reconcile()

			assert.Len(t, w.ops("upload"), 1, "the next rotation's target, once a listing shows the slot free")
		})
	}
}

// TestNewLeaderRelistsALeafBeingDeleted becomes leader of a full zone whose own leaf Cloudflare still lists as pending
// deletion, as after a failover right after a delete: it lists again one poll later, and once the leaf is gone its slot
// takes the hostname waiting for one.
func TestNewLeaderRelistsALeafBeingDeleted(t *testing.T) {
	w := newWorld(t)

	for range 9 {
		w.addLeaf(w.sibling, "us-1", start.Add(25*day))
	}

	dying := w.addOwnLeaf(w.ca, start.Add(20*day))
	w.certs[len(w.certs)-1].Status = cloudflare.StatusPendingDeletion
	w.desire("new.example.com")
	w.start()

	res := w.reconcile()
	require.Empty(t, w.ops("upload"), "full while the leaf is being deleted")
	assert.Equal(t, poll, res.RequeueAfter, "a listing is due one poll later")

	w.certs = slices.DeleteFunc(w.certs, func(c cloudflare.Certificate) bool { return c.ID == dying })
	w.advance(poll)
	w.forget()
	w.reconcile()

	uploads := w.ops("upload")
	require.Len(t, uploads, 1, "the freed slot takes a new leaf")
	assert.Equal(t, []string{"new.example.com"}, w.linksTo(uploads[0].cert), "linked to the waiting hostname")
}

// TestLeafListedAsDeletedIsNotPolled lists an own leaf as deleted, a status Cloudflare never moves on from: it keeps
// counting toward the zone's ten, but the zone doesn't list the certificates again every poll for it.
func TestLeafListedAsDeletedIsNotPolled(t *testing.T) {
	w := newWorld(t)
	w.addOwnLeaf(w.ca, start.Add(20*day), "a.example.com")
	w.addOwnLeaf(w.ca, start.Add(20*day))
	w.certs[len(w.certs)-1].Status = cloudflare.StatusDeleted
	w.desire("a.example.com")
	w.start()

	for _, after := range []time.Duration{0, resync} {
		w.advance(after)
		assert.Equal(t, resync, w.reconcile().RequeueAfter, "back at the next resync, %s in", after)
	}

	w.advance(poll)
	w.forget()
	w.reconcile()

	assert.Empty(t, w.ops("list"), "no listing a poll later")
}

// TestLeafBeingDeletedListedOncePerPoll reconciles a zone whose own leaf is pending deletion several times within one
// poll, as a batched resync pass or watched changes do: the certificates are listed once per poll, not per reconcile.
func TestLeafBeingDeletedListedOncePerPoll(t *testing.T) {
	w := newWorld(t)
	w.addOwnLeaf(w.ca, start.Add(20*day), "a.example.com")
	w.addOwnLeaf(w.ca, start.Add(20*day))
	w.certs[len(w.certs)-1].Status = cloudflare.StatusPendingDeletion
	w.desire("a.example.com")
	w.start()

	for range 4 {
		w.reconcile()
		w.advance(poll / 4)
	}

	assert.Len(t, w.ops("list"), 1, "one listing within the poll")

	w.forget()
	w.reconcile()

	assert.Len(t, w.ops("list"), 1, "and the next once the poll has passed")
}

// TestLeafListedAsDeletedLeavesTheGauges counts an own leaf Cloudflare lists as deleted, a status that never changes, in
// neither the leaves gauge nor the previous-CA gauge the PKI waits on; one pending deletion still counts in both.
func TestLeafListedAsDeletedLeavesTheGauges(t *testing.T) {
	for _, tt := range []struct {
		status           cloudflare.Status
		leaves, previous int64
	}{
		{status: cloudflare.StatusPendingDeletion, leaves: 2, previous: 1},
		{status: cloudflare.StatusDeleted, leaves: 1, previous: 0},
	} {
		t.Run(string(tt.status), func(t *testing.T) {
			w := newWorld(t)
			w.addOwnLeaf(w.ca, start.Add(20*day), "a.example.com")
			w.addOwnLeaf(w.oldCA, start.Add(20*day))
			w.certs[len(w.certs)-1].Status = tt.status
			w.desire("a.example.com")
			w.start()

			w.reconcile()

			assert.Equal(t, tt.leaves, w.gauge("cloudflare_aop.leaves"))
			assert.Equal(t, tt.previous, w.gauge("cloudflare_aop.leaves.previous_ca"))
		})
	}
}

// TestTimedOutDeletionIsRetried deletes again an own leaf whose deletion Cloudflare gave up on, once nothing points at
// it, instead of leaving it to hold a slot; a retry that fails too is reported once.
func TestTimedOutDeletionIsRetried(t *testing.T) {
	t.Run("retried", func(t *testing.T) {
		w := newWorld(t)
		stuck := w.addOwnLeaf(w.ca, start.Add(20*day))
		w.certs[0].Status = cloudflare.StatusDeletionTimedOut
		w.desire("new.example.com")
		w.start()

		w.reconcile()

		assert.Contains(t, w.ops("delete"), call{op: "delete", cert: stuck})
		assert.NotContains(t, w.ops("write"), call{op: "write", hostname: "new.example.com", cert: stuck},
			"never a target")
	})

	t.Run("retry fails", func(t *testing.T) {
		w := newWorld(t)
		w.addOwnLeaf(w.ca, start.Add(20*day))
		w.certs[0].Status = cloudflare.StatusDeletionTimedOut
		w.desire("a.example.com")
		w.fail = func(c call) error {
			if c.op == "delete" {
				return errBoom
			}

			return nil
		}
		w.start()

		require.Error(t, w.reconcileErr())
		w.advance(resync)
		require.Error(t, w.reconcileErr())

		assert.Len(t, w.eventsWith("CloudflareError"), 1, "reported once")
	})
}

// TestSameFailureReportedOnce records one CloudflareError Event for a failure that repeats on every retry, again once
// it changes, and again after the zone has reconciled cleanly in between.
func TestSameFailureReportedOnce(t *testing.T) {
	w := newWorld(t)
	w.desire("a.example.com")
	w.fail = func(c call) error {
		if c.op == "list" {
			return errBoom
		}

		return nil
	}
	w.start()

	for range 3 {
		require.Error(t, w.reconcileErr())
	}

	assert.Len(t, w.eventsWith("CloudflareError"), 1, "once for a failure repeating on every retry")

	w.fail = nil
	w.reconcile()
	w.fail = func(c call) error {
		if c.op == "list" {
			return errBoom
		}

		return nil
	}
	w.advance(resync)
	require.Error(t, w.reconcileErr())

	assert.Len(t, w.eventsWith("CloudflareError"), 2, "again after a clean reconcile")
}

// failListWith makes every certificate list fail with the error next returns.
func failListWith(w *world, next func() error) {
	w.fail = func(c call) error {
		if c.op == "list" {
			return next()
		}

		return nil
	}
}

// TestNewGatewayToldOfAnOngoingFailure records the failure's Event on a Gateway that starts serving the zone while the
// failure goes on, and only on it.
func TestNewGatewayToldOfAnOngoingFailure(t *testing.T) {
	w := newWorld(t)
	w.desire("a.example.com")
	failListWith(w, func() error { return &cloudflare.Error{Op: "list certificates", StatusCode: 500} })
	w.start()

	require.Error(t, w.reconcileErr())

	internal := types.NamespacedName{Namespace: "edge", Name: "internal"}
	w.gatewayOf = map[string]types.NamespacedName{"b.example.com": internal}
	w.desire("b.example.com")
	require.Error(t, w.reconcileErr())

	failed := w.eventsWith("CloudflareError")
	require.Len(t, failed, 2)
	assert.Equal(t, "Gateway/edge/public", failed[0].regarding)
	assert.Equal(t, "Gateway/edge/internal", failed[1].regarding, "the new Gateway is told")
}

// TestFailuresComparedByAStableKey records a new Event when a failure changes, and none when the same network failure
// only names another local port.
func TestFailuresComparedByAStableKey(t *testing.T) {
	t.Run("the failure changes", func(t *testing.T) {
		w := newWorld(t)
		w.desire("a.example.com")

		status := 500

		failListWith(w, func() error { return &cloudflare.Error{Op: "list certificates", StatusCode: status} })
		w.start()

		require.Error(t, w.reconcileErr())

		status = 502

		require.Error(t, w.reconcileErr())

		assert.Len(t, w.eventsWith("CloudflareError"), 2)
	})

	t.Run("the same network failure on another port", func(t *testing.T) {
		w := newWorld(t)
		w.desire("a.example.com")

		port := 50000

		failListWith(w, func() error {
			port++

			return fmt.Errorf("list certificates: %w", &net.OpError{
				Op: "dial", Net: "tcp", Source: &net.TCPAddr{Port: port}, Err: errors.New("connection refused"),
			})
		})
		w.start()

		for range 3 {
			require.Error(t, w.reconcileErr())
		}

		assert.Len(t, w.eventsWith("CloudflareError"), 1)
	})
}
