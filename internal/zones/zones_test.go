package zones_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/zones"
)

const resync = 10 * time.Minute

var (
	exampleCom   = cloudflare.Zone{ID: "zone-com", Name: "example.com"}
	euExampleCom = cloudflare.Zone{ID: "zone-eu", Name: "eu.example.com"}
	exampleOrg   = cloudflare.Zone{ID: "zone-org", Name: "example.org"}
)

func newZones(t *testing.T, lister zones.Lister, allowlist ...string) *zones.Zones {
	t.Helper()

	return zones.New(zones.Params{
		Lister: lister,
		Config: cloudflare.Config{Zones: allowlist},
		Logger: slog.New(slog.DiscardHandler),
	})
}

// run starts the zone-list runnable for z and stops it when the test ends.
func run(t *testing.T, z *zones.Zones) {
	t.Helper()

	r := z.Runnable(resync)

	leader, ok := r.(manager.LeaderElectionRunnable)
	require.True(t, ok)
	assert.True(t, leader.NeedLeaderElection(), "only the leader lists zones")

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- r.Start(ctx) }()

	t.Cleanup(func() {
		cancel()
		assert.NoError(t, <-done)
	})
}

// receive returns the zones sent on z's events until none comes before every goroutine in the bubble blocks.
// It leaves out the zero Zone that marks each complete listing; receiveAll keeps it.
func receive(t *testing.T, z *zones.Zones) []cloudflare.Zone {
	t.Helper()

	var got []cloudflare.Zone

	for _, zone := range receiveAll(t, z) {
		if zone != (cloudflare.Zone{}) {
			got = append(got, zone)
		}
	}

	return got
}

func receiveAll(t *testing.T, z *zones.Zones) []cloudflare.Zone {
	t.Helper()

	var got []cloudflare.Zone

	for {
		synctest.Wait()

		select {
		case e := <-z.Events():
			got = append(got, e.Object)
		default:
			return got
		}
	}
}

func TestResolve(t *testing.T) {
	tests := []struct {
		name      string
		listed    []cloudflare.Zone
		allowlist []string
		hostname  string
		want      zones.Resolution
	}{
		{
			name:     "longest suffix wins",
			listed:   []cloudflare.Zone{exampleCom, euExampleCom},
			hostname: "api.eu.example.com",
			want:     zones.Resolution{Zone: euExampleCom, Outcome: zones.Resolved},
		},
		{
			name:     "shorter zone for its own hostnames",
			listed:   []cloudflare.Zone{exampleCom, euExampleCom},
			hostname: "api.example.com",
			want:     zones.Resolution{Zone: exampleCom, Outcome: zones.Resolved},
		},
		{
			name:     "the zone apex",
			listed:   []cloudflare.Zone{exampleCom},
			hostname: "example.com",
			want:     zones.Resolution{Zone: exampleCom, Outcome: zones.Resolved},
		},
		{
			name:     "suffixes match whole labels",
			listed:   []cloudflare.Zone{exampleCom},
			hostname: "shop.badexample.com",
			want:     zones.Resolution{Outcome: zones.NoZone},
		},
		{
			name:     "no zone",
			listed:   []cloudflare.Zone{exampleCom},
			hostname: "shop.example.net",
			want:     zones.Resolution{Outcome: zones.NoZone},
		},
		{
			name:      "owning zone outside the allowlist is never reassigned to a shorter one",
			listed:    []cloudflare.Zone{exampleCom, euExampleCom},
			allowlist: []string{"example.com"},
			hostname:  "api.eu.example.com",
			want:      zones.Resolution{Zone: euExampleCom, Outcome: zones.NotAllowed},
		},
		{
			name:      "owning zone on the allowlist",
			listed:    []cloudflare.Zone{exampleCom, euExampleCom},
			allowlist: []string{"example.com"},
			hostname:  "api.example.com",
			want:      zones.Resolution{Zone: exampleCom, Outcome: zones.Resolved},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lister := NewMockLister(gomock.NewController(t))
				lister.EXPECT().ListZones(gomock.Any()).Return(tt.listed, nil)

				z := newZones(t, lister, tt.allowlist...)
				run(t, z)
				receive(t, z)

				assert.Equal(t, tt.want, z.Resolve(tt.hostname))
			})
		})
	}
}

func TestResolveNothingBeforeTheFirstCompleteList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lister := NewMockLister(gomock.NewController(t))
		lister.EXPECT().ListZones(gomock.Any()).Return(nil, errors.New("cloudflare unreachable"))

		z := newZones(t, lister)

		assert.Equal(t, zones.Resolution{Outcome: zones.NotListed}, z.Resolve("api.example.com"), "before any listing")

		run(t, z)
		assert.Empty(t, receive(t, z))

		assert.Equal(t, zones.Resolution{Outcome: zones.NotListed}, z.Resolve("api.example.com"),
			"a failed first listing reports no hostname as zoneless")
	})
}

// TestRunnable lists at start and every resync: the first complete listing sends every allowed zone, a later one only
// the zones that appeared, and a failed one sends nothing and keeps resolving against the last complete list.
func TestRunnable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lister := NewMockLister(gomock.NewController(t))
		gomock.InOrder(
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom, exampleOrg}, nil),
			lister.EXPECT().
				ListZones(gomock.Any()).
				Return([]cloudflare.Zone{exampleCom, euExampleCom, exampleOrg}, nil),
			lister.EXPECT().ListZones(gomock.Any()).Return(nil, errors.New("page 2 failed")),
		)

		z := newZones(t, lister, "example.com", "eu.example.com")
		start := time.Now()

		run(t, z)
		assert.Equal(t, []cloudflare.Zone{exampleCom}, receive(t, z),
			"the first listing sends every allowed zone, and never example.org")
		assert.Equal(t, zones.Resolution{Zone: exampleCom, Outcome: zones.Resolved}, z.Resolve("api.eu.example.com"))

		time.Sleep(resync)
		assert.Equal(t, []cloudflare.Zone{euExampleCom}, receive(t, z), "a later listing sends only the new zone")
		assert.Equal(t, zones.Resolution{Zone: euExampleCom, Outcome: zones.Resolved}, z.Resolve("api.eu.example.com"))

		time.Sleep(resync)
		assert.Empty(t, receive(t, z), "a failed listing sends nothing")
		assert.Equal(t, zones.Resolution{Zone: euExampleCom, Outcome: zones.Resolved}, z.Resolve("api.eu.example.com"),
			"a failed listing keeps the last complete list")
		assert.Equal(t, 2*resync, time.Since(start), "one listing at start and one per resync")
	})
}

// TestZoneRemovedFromTheAllowlist shows a zone that held own links, once off the allowlist, gets no events, so no
// calls, and is named as unmanaged among the recorded zones, for the controller to report once and leave as it is.
func TestZoneRemovedFromTheAllowlist(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lister := NewMockLister(gomock.NewController(t))
		lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom, exampleOrg}, nil)

		z := newZones(t, lister, "example.com")
		run(t, z)

		assert.Equal(t, []cloudflare.Zone{exampleCom}, receive(t, z))
		assert.Equal(t, zones.NotAllowed, z.Resolve("shop.example.org").Outcome)
		assert.Equal(t, []string{"example.org"}, z.Unmanaged([]string{"example.com", "example.org"}))
	})
}

func TestUnmanagedWithoutAnAllowlist(t *testing.T) {
	z := newZones(t, NewMockLister(gomock.NewController(t)))

	assert.Empty(t, z.Unmanaged([]string{"example.com", "example.org"}), "without an allowlist every zone is managed")
}

// TestZoneAddedAgainWithANewID sends a zone again when a listing holds its name with a new ID, as after it was deleted
// and added again in Cloudflare, and calls the old one stale.
func TestZoneAddedAgainWithANewID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		readded := cloudflare.Zone{ID: "zone-com-2", Name: "example.com"}

		lister := NewMockLister(gomock.NewController(t))
		gomock.InOrder(
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom}, nil),
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{readded}, nil).AnyTimes(),
		)

		z := newZones(t, lister)
		assert.False(t, z.Stale(exampleCom), "nothing is stale before the first listing")

		run(t, z)
		assert.Equal(t, []cloudflare.Zone{exampleCom}, receive(t, z))
		assert.False(t, z.Stale(exampleCom))

		time.Sleep(resync)
		assert.Equal(t, []cloudflare.Zone{readded}, receive(t, z), "the new ID is sent")
		assert.True(t, z.Stale(exampleCom), "the old ID is stale")
		assert.False(t, z.Stale(readded))
		assert.True(t, z.Stale(exampleOrg), "a zone the listing doesn't hold is stale")
	})
}

// TestCompleteListingsAreMarked follows every complete listing's zones with the zero Zone, so the controller can report
// what discovery skipped even when no zone is managed, and sends nothing for a failed listing.
func TestCompleteListingsAreMarked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lister := NewMockLister(gomock.NewController(t))
		gomock.InOrder(
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom}, nil),
			lister.EXPECT().ListZones(gomock.Any()).Return(nil, errors.New("boom")),
			lister.EXPECT().ListZones(gomock.Any()).Return(nil, nil).AnyTimes(),
		)

		z := newZones(t, lister)
		run(t, z)

		assert.Equal(t, []cloudflare.Zone{exampleCom, {}}, receiveAll(t, z))

		time.Sleep(resync)
		assert.Empty(t, receiveAll(t, z), "a failed listing sends nothing")

		time.Sleep(resync)
		assert.Equal(t, []cloudflare.Zone{{}}, receiveAll(t, z), "an empty listing is complete too")
	})
}

// TestSameNamedZonesKeepOne keeps the lowest ID for a name a listing holds twice, so listings returning the same two
// zones in opposite orders keep the same zone managed, sent once and never stale.
func TestSameNamedZonesKeepOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		twin := cloudflare.Zone{ID: "zone-com-2", Name: "example.com"}

		lister := NewMockLister(gomock.NewController(t))
		gomock.InOrder(
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{twin, exampleCom}, nil),
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom, twin}, nil).AnyTimes(),
		)

		z := newZones(t, lister)
		run(t, z)

		assert.Equal(t, []cloudflare.Zone{exampleCom}, receive(t, z))
		assert.False(t, z.Stale(exampleCom))

		time.Sleep(resync)
		assert.Empty(t, receive(t, z), "the same zone, so nothing is sent again")
		assert.False(t, z.Stale(exampleCom))
		assert.Equal(t, exampleCom, z.Resolve("api.example.com").Zone)
	})
}

// TestZoneSentWheneverItsIDChanges sends a zone each time the ID kept for its name changes, back to an earlier one
// included.
func TestZoneSentWheneverItsIDChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := cloudflare.Zone{ID: "zone-com-2", Name: "example.com"}

		lister := NewMockLister(gomock.NewController(t))
		gomock.InOrder(
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom}, nil),
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{b}, nil),
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom}, nil).AnyTimes(),
		)

		z := newZones(t, lister)
		run(t, z)

		assert.Equal(t, []cloudflare.Zone{exampleCom}, receive(t, z))
		time.Sleep(resync)
		assert.Equal(t, []cloudflare.Zone{b}, receive(t, z))
		time.Sleep(resync)
		assert.Equal(t, []cloudflare.Zone{exampleCom}, receive(t, z), "back to the first ID, sent again")
	})
}

// TestZoneSentAgainAfterAListingWithoutIt sends a zone again, with the same ID, when a complete listing holds it after
// one that didn't, as when the token briefly lost access to it: the reconcile that found it stale ended its requeues.
func TestZoneSentAgainAfterAListingWithoutIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lister := NewMockLister(gomock.NewController(t))
		gomock.InOrder(
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom, exampleOrg}, nil),
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleOrg}, nil),
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom, exampleOrg}, nil).AnyTimes(),
		)

		z := newZones(t, lister)
		run(t, z)

		assert.Equal(t, []cloudflare.Zone{exampleCom, exampleOrg}, receive(t, z))

		time.Sleep(resync)
		assert.Empty(t, receive(t, z), "nothing new")
		assert.True(t, z.Stale(exampleCom), "the missing zone is stale")

		time.Sleep(resync)
		assert.Equal(t, []cloudflare.Zone{exampleCom}, receive(t, z), "back in the listing, sent again")
		assert.False(t, z.Stale(exampleCom))
	})
}

func newClearingZones(t *testing.T, lister zones.Lister, logger *slog.Logger, allowlist, clearZones []string,
) *zones.Zones {
	t.Helper()

	return zones.New(zones.Params{
		Lister: lister,
		Config: cloudflare.Config{Zones: allowlist, ClearZones: clearZones},
		Logger: logger,
	})
}

// TestZoneListedForClearing resolves a hostname in a zone listed for clearing as Clearing, never assigned to a shorter
// zone, with or without an allowlist, and leaves the zone out of the managed and the unmanaged zones alike.
func TestZoneListedForClearing(t *testing.T) {
	for _, allowlist := range [][]string{nil, {"example.com"}} {
		t.Run(fmt.Sprintf("allowlist %v", allowlist), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lister := NewMockLister(gomock.NewController(t))
				lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom, euExampleCom}, nil)

				z := newClearingZones(t, lister, slog.New(slog.DiscardHandler), allowlist, []string{"eu.example.com"})
				run(t, z)
				receive(t, z)

				assert.Equal(t, zones.Resolution{Zone: euExampleCom, Outcome: zones.Clearing},
					z.Resolve("api.eu.example.com"), "never assigned to example.com")
				assert.Equal(
					t,
					zones.Resolution{Zone: exampleCom, Outcome: zones.Resolved},
					z.Resolve("api.example.com"),
				)
				assert.True(t, z.Clearing("eu.example.com"))
				assert.False(t, z.Clearing("example.com"))
				assert.False(t, z.Managed("eu.example.com"))
				assert.True(t, z.Managed("example.com"))
				assert.Empty(t, z.Unmanaged([]string{"example.com", "eu.example.com"}),
					"a listed zone isn't reported as outside the allowlist")
			})
		})
	}
}

// TestListedZoneSentOncePerListingThatNewlyHoldsIt sends a zone listed for clearing as a managed zone is sent: once
// when a listing first holds it, again only after a listing without it, and never while the token doesn't list it,
// which is logged once.
func TestListedZoneSentOncePerListingThatNewlyHoldsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lister := NewMockLister(gomock.NewController(t))
		gomock.InOrder(
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom}, nil),
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom}, nil),
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom, exampleOrg}, nil),
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom, exampleOrg}, nil),
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom}, nil),
			lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleCom, exampleOrg}, nil).AnyTimes(),
		)

		var logs bytes.Buffer

		z := newClearingZones(t, lister, slog.New(slog.NewJSONHandler(&logs, nil)), nil, []string{"example.org"})
		run(t, z)

		assert.Equal(t, []cloudflare.Zone{exampleCom}, receive(t, z), "not listed by the token, never sent")
		time.Sleep(resync)
		assert.Empty(t, receive(t, z))
		assert.Equal(t, 1, strings.Count(logs.String(), `"zone":"example.org"`),
			"a listed zone the token doesn't list is logged once: %s", logs.String())

		time.Sleep(resync)
		assert.Equal(t, []cloudflare.Zone{exampleOrg}, receive(t, z), "sent once the token lists it")
		time.Sleep(resync)
		assert.Empty(t, receive(t, z), "not sent again by the next listing")
		time.Sleep(resync)
		assert.Empty(t, receive(t, z))
		time.Sleep(resync)
		assert.Equal(t, []cloudflare.Zone{exampleOrg}, receive(t, z), "sent again after a listing without it")
	})
}

// TestListOnce lists the zones once, as the cleanup command does with no runnable: it resolves hostnames against the
// listing and returns it, and a failed listing returns the error and keeps the last complete one.
func TestListOnce(t *testing.T) {
	twin := cloudflare.Zone{ID: "zone-com-2", Name: "example.com"}

	lister := NewMockLister(gomock.NewController(t))
	gomock.InOrder(
		lister.EXPECT().ListZones(gomock.Any()).Return([]cloudflare.Zone{exampleOrg, twin, exampleCom}, nil),
		lister.EXPECT().ListZones(gomock.Any()).Return(nil, errors.New("page 2 failed")),
	)

	z := newZones(t, lister)

	listed, err := z.List(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []cloudflare.Zone{exampleCom, exampleOrg}, listed, "one zone per name, the lowest ID, by name")
	assert.Equal(t, zones.Resolution{Zone: exampleCom, Outcome: zones.Resolved}, z.Resolve("api.example.com"))

	_, err = z.List(t.Context())
	require.ErrorContains(t, err, "page 2 failed")
	assert.Equal(t, zones.Resolution{Zone: exampleOrg, Outcome: zones.Resolved}, z.Resolve("shop.example.org"),
		"a failed listing keeps the last complete list")

	select {
	case e := <-z.Events():
		assert.Failf(t, "the one-off listing sends nothing", "%v", e.Object)
	default:
	}
}
