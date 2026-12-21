package zones_test

import (
	"context"
	"errors"
	"log/slog"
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
func receive(t *testing.T, z *zones.Zones) []cloudflare.Zone {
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

func TestEventsCarryTheZone(t *testing.T) {
	_ = newZones(t, NewMockLister(gomock.NewController(t))).Events()
}
