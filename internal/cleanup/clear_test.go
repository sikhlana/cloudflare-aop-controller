package cleanup_test

import (
	"context"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cleanup"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves/leavestest"
)

const (
	day      = 24 * time.Hour
	zoneID   = "zone-org"
	zoneName = "example.org"
)

var (
	now     = time.Now()
	zone    = cloudflare.Zone{ID: zoneID, Name: zoneName}
	errBoom = errors.New("boom")
)

// call is one call clearing made to Cloudflare or the record.
type call struct {
	op       string
	hostname string
	cert     string
}

// fakeZone is a zone as Cloudflare holds it and the record, behind the generated mocks.
type fakeZone struct {
	t *testing.T

	// ca signs eu-1's leaves; sibling signs us-1's. The bundle holds both, and no CA Secret exists at all.
	ca      leavestest.CA
	sibling leavestest.CA

	certs  []cloudflare.Certificate
	links  map[string]cloudflare.Link
	record map[string]bool
	nextID int

	// fail, when set, returns the error a call fails with, or nil to let it through.
	fail func(c call) error

	// ctx is the context Clear was given, which every call must carry as it is.
	ctx   context.Context //nolint:containedctx // Compared against each call's.
	calls []call
}

func newFakeZone(t *testing.T) *fakeZone {
	t.Helper()

	return &fakeZone{
		t:       t,
		ca:      leavestest.NewCA(t, "eu-1 a", now.Add(365*day)),
		sibling: leavestest.NewCA(t, "us-1 a", now.Add(365*day)),
		links:   map[string]cloudflare.Link{},
		record:  map[string]bool{},
	}
}

// addCert uploads a certificate and links hostnames to it, enabled and active.
func (f *fakeZone) addCert(certPEM string, hostnames ...string) string {
	f.nextID++
	id := fmt.Sprintf("cert-%02d", f.nextID)
	f.certs = append(f.certs, cloudflare.Certificate{ID: id, PEM: certPEM, Status: cloudflare.StatusActive})

	for _, h := range hostnames {
		f.links[h] = cloudflare.Link{
			Hostname: h, Linked: true, CertificateID: id, CertificatePEM: certPEM,
			Enabled: cloudflare.EnabledTrue, Status: cloudflare.StatusActive,
		}
	}

	return id
}

// addOwnLeaf uploads an eu-1 leaf, links hostnames to it and records them, as this cluster left them.
func (f *fakeZone) addOwnLeaf(hostnames ...string) string {
	id := f.addCert(f.ca.Leaf(f.t, "eu-1", now.Add(20*day)), hostnames...)

	for _, h := range hostnames {
		f.record[h] = true
	}

	return id
}

// clear clears the zone, with served as the hostnames the routes serve there.
func (f *fakeZone) clear(served ...string) cleanup.Outcome {
	f.t.Helper()

	return f.clearAgain(nil, served...)
}

// clearAgain clears the zone again, with the served hostnames an earlier clearing settled.
func (f *fakeZone) clearAgain(settled map[string]bool, served ...string) cleanup.Outcome {
	f.t.Helper()

	ctrl := gomock.NewController(f.t)

	cf := NewMockCloudflare(ctrl)
	cf.EXPECT().ListCertificates(gomock.Any(), zoneID).DoAndReturn(f.listCertificates).AnyTimes()
	cf.EXPECT().ReadHostname(gomock.Any(), zoneID, gomock.Any()).DoAndReturn(f.readHostname).AnyTimes()
	cf.EXPECT().WriteHostname(gomock.Any(), zoneID, gomock.Any()).DoAndReturn(f.writeHostname).AnyTimes()
	cf.EXPECT().Delete(gomock.Any(), zoneID, gomock.Any()).DoAndReturn(f.delete).AnyTimes()

	record := NewMockRecord(ctrl)
	record.EXPECT().Hostnames(zoneName).DoAndReturn(func(string) []string {
		return slices.Sorted(maps.Keys(f.record))
	}).AnyTimes()
	record.EXPECT().Remove(gomock.Any(), zoneName, gomock.Any()).DoAndReturn(f.remove).AnyTimes()

	f.ctx = f.t.Context()

	return cleanup.Clear(f.ctx, cleanup.Zone{
		Zone:       zone,
		Served:     served,
		Settled:    settled,
		Policy:     leaves.Policy{Name: "eu-1", Bundle: leavestest.Bundle(f.t, f.ca, f.sibling), RenewBefore: 10 * day},
		Cloudflare: cf,
		Record:     record,
		Logger:     slog.New(slog.DiscardHandler),
	})
}

func (f *fakeZone) do(ctx context.Context, c call) error {
	require.Equal(f.t, ctx, f.ctx, "every call carries the caller's context as it is, never marked periodic")

	f.calls = append(f.calls, c)

	if f.fail != nil {
		return f.fail(c)
	}

	return nil
}

func (f *fakeZone) listCertificates(ctx context.Context, _ string) ([]cloudflare.Certificate, error) {
	if err := f.do(ctx, call{op: "list"}); err != nil {
		return nil, err
	}

	return slices.Clone(f.certs), nil
}

func (f *fakeZone) readHostname(ctx context.Context, _, hostname string) (cloudflare.Link, error) {
	if err := f.do(ctx, call{op: "read", hostname: hostname}); err != nil {
		return cloudflare.Link{}, err
	}

	if l, ok := f.links[hostname]; ok {
		return l, nil
	}

	return cloudflare.Link{Hostname: hostname}, nil
}

func (f *fakeZone) writeHostname(ctx context.Context, _ string, w cloudflare.Write) error {
	require.True(f.t, w.Void, "clearing only voids")

	if err := f.do(ctx, call{op: "void", hostname: w.Hostname, cert: w.CertificateID}); err != nil {
		return err
	}

	delete(f.links, w.Hostname)

	return nil
}

func (f *fakeZone) delete(ctx context.Context, _, id string) error {
	if err := f.do(ctx, call{op: "delete", cert: id}); err != nil {
		return err
	}

	for _, l := range f.links {
		if l.CertificateID == id && l.Enabled != cloudflare.EnabledNull {
			return errors.New("the certificate is linked to a hostname")
		}
	}

	f.certs = slices.DeleteFunc(f.certs, func(c cloudflare.Certificate) bool { return c.ID == id })

	return nil
}

func (f *fakeZone) remove(ctx context.Context, _ string, hostnames ...string) error {
	for _, h := range hostnames {
		if err := f.do(ctx, call{op: "forget", hostname: h}); err != nil {
			return err
		}

		delete(f.record, h)
	}

	return nil
}

// ops returns the calls with the operation, in order.
func (f *fakeZone) ops(op string) []call {
	var out []call

	for _, c := range f.calls {
		if c.op == op {
			out = append(out, c)
		}
	}

	return out
}

func (f *fakeZone) certIDs() []string {
	var out []string

	for _, c := range f.certs {
		out = append(out, c.ID)
	}

	return out
}

func TestClearVoidsOwnLinks(t *testing.T) {
	f := newFakeZone(t)
	own := f.addOwnLeaf("old.example.org")

	out := f.clear()

	assert.Equal(t, []call{{op: "void", hostname: "old.example.org", cert: own}}, f.ops("void"),
		"the own link is written with enabled null")
	assert.Empty(t, f.record, "the voided hostname is forgotten")
	assert.Equal(t, []call{{op: "delete", cert: own}}, f.ops("delete"), "then its leaf is deleted")
	assert.Empty(t, out.Left)
	assert.True(t, out.Progressed)
	require.NoError(t, out.Err)
}

func TestClearLeavesSiblingLinks(t *testing.T) {
	f := newFakeZone(t)
	f.addCert(f.sibling.Leaf(t, "us-1", now.Add(20*day)), "api.example.org")
	f.record["api.example.org"] = true

	out := f.clear()

	assert.Empty(t, f.ops("void"), "no link write for a sibling's link")
	assert.Empty(t, f.ops("delete"), "nor a delete of its leaf")
	assert.Empty(t, f.record, "the hostname is forgotten, since it points at no own leaf")
	assert.Empty(t, out.Left)
	assert.True(t, out.Progressed)
}

func TestClearReadsHostnamesTheRecordLost(t *testing.T) {
	f := newFakeZone(t)
	own := f.addCert(f.ca.Leaf(t, "eu-1", now.Add(20*day)), "shop.example.org")

	out := f.clear("shop.example.org")

	assert.Equal(t, []call{{op: "void", hostname: "shop.example.org", cert: own}}, f.ops("void"))
	assert.Empty(t, f.ops("forget"), "nothing to forget")
	assert.Empty(t, f.certs, "its leaf is deleted")
	assert.Empty(t, out.Left)
}

func TestClearVoidsDisabledOwnLinks(t *testing.T) {
	f := newFakeZone(t)
	own := f.addOwnLeaf("old.example.org")

	l := f.links["old.example.org"]
	l.Enabled = cloudflare.EnabledFalse
	f.links["old.example.org"] = l

	f.clear()

	assert.Equal(t, []call{{op: "void", hostname: "old.example.org", cert: own}}, f.ops("void"),
		"a disabled link still holds the leaf and blocks zone-level AOP")
	assert.Empty(t, f.certs)
}

func TestClearKeepsAHostnameWhoseVoidFails(t *testing.T) {
	f := newFakeZone(t)
	own := f.addOwnLeaf("old.example.org")
	f.fail = func(c call) error {
		if c.op == "void" {
			return errBoom
		}

		return nil
	}

	out := f.clear()

	assert.True(t, f.record["old.example.org"], "the record still names it")
	assert.Empty(t, f.ops("delete"), "the leaf it points at isn't deleted")
	assert.Equal(t, []string{own}, f.certIDs())
	assert.Equal(t, []cleanup.Left{
		{Zone: zoneName, Hostname: "old.example.org", Reason: cleanup.ReasonVoidFailed, Err: errBoom},
		{Zone: zoneName, Certificate: own, Reason: cleanup.ReasonLeafLinked},
	}, out.Left)
	require.ErrorIs(t, out.Err, errBoom)
	assert.False(t, out.DeleteFailed, "no delete was tried")
	assert.False(t, out.Progressed)
}

func TestClearDeletesEveryOwnLeafOnceVoided(t *testing.T) {
	f := newFakeZone(t)
	first := f.addOwnLeaf("a.example.org", "b.example.org")
	second := f.addOwnLeaf("c.example.org")
	spare := f.addCert(f.ca.Leaf(t, "eu-1", now.Add(25*day)))

	out := f.clear()

	assert.Len(t, f.ops("void"), 3)
	assert.Equal(t, []call{{op: "delete", cert: first}, {op: "delete", cert: second}, {op: "delete", cert: spare}},
		f.ops("delete"), "both linked leaves and the one nothing links to")
	assert.Empty(t, f.certs)
	assert.Empty(t, out.Left)
}

func TestClearDeletesALeafNothingLinksTo(t *testing.T) {
	f := newFakeZone(t)
	own := f.addOwnLeaf()

	out := f.clear()

	assert.Empty(t, f.ops("read"), "nothing recorded or served, so nothing to read")
	assert.Equal(t, []call{{op: "delete", cert: own}}, f.ops("delete"))
	assert.Empty(t, out.Left)
}

func TestClearNeverDeletesCertificatesItDoesntOwn(t *testing.T) {
	f := newFakeZone(t)
	rogue := leavestest.NewCA(t, "rogue", now.Add(365*day))
	expiredSibling := f.addCert(f.sibling.Leaf(t, "us-1", now.Add(-day)))
	impostor := f.addCert(rogue.Leaf(t, "eu-1", now.Add(20*day)))
	f.addCert(rogue.Issue(t, pkix.Name{CommonName: "someone else"}, now.Add(20*day)))

	out := f.clear()

	assert.Empty(t, f.ops("delete"))
	assert.Contains(t, f.certIDs(), expiredSibling)
	assert.Contains(t, f.certIDs(), impostor)
	assert.Empty(t, out.Left, "none of them is this cluster's to leave")
	assert.False(t, out.Progressed)
}

// TestClearSkipsLeavesBeingDeleted leaves an own leaf Cloudflare lists as pending deletion or deleted: it's neither
// deleted again nor left.
func TestClearSkipsLeavesBeingDeleted(t *testing.T) {
	for _, status := range []cloudflare.Status{cloudflare.StatusPendingDeletion, cloudflare.StatusDeleted} {
		t.Run(string(status), func(t *testing.T) {
			f := newFakeZone(t)
			f.addOwnLeaf()
			f.certs[0].Status = status

			out := f.clear()

			assert.Empty(t, f.ops("delete"))
			assert.Empty(t, out.Left)
		})
	}
}

// TestClearDeleteRefused leaves a leaf whose delete fails, as Cloudflare may refuse while the voids settle, and says a
// delete failed.
func TestClearDeleteRefused(t *testing.T) {
	f := newFakeZone(t)
	own := f.addOwnLeaf("old.example.org")
	f.fail = func(c call) error {
		if c.op == "delete" {
			return errBoom
		}

		return nil
	}

	out := f.clear()

	assert.True(t, f.record["old.example.org"], "voided, and kept recorded while its leaf is left")
	assert.Equal(t, []cleanup.Left{
		{Zone: zoneName, Certificate: own, Reason: cleanup.ReasonLeafLinked, Err: errBoom},
	}, out.Left)
	assert.True(t, out.DeleteFailed)
	assert.True(t, out.Progressed)
	require.NoError(t, out.Err, "a failed delete isn't a failed call for the leader's backoff")
}

// TestClearAfterAFailedRead keeps a hostname whose read failed recorded and goes on with the rest, but deletes no own
// leaf, since that hostname may point at any of them.
func TestClearAfterAFailedRead(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		t.Run(fmt.Sprintf("recorded %t", recorded), func(t *testing.T) {
			f := newFakeZone(t)
			linked := f.addOwnLeaf("b.example.org")
			spare := f.addOwnLeaf()

			var served []string

			if recorded {
				f.record["a.example.org"] = true
			} else {
				served = []string{"a.example.org"}
			}

			f.fail = func(c call) error {
				if c.op == "read" && c.hostname == "a.example.org" {
					return errBoom
				}

				return nil
			}

			out := f.clear(served...)

			assert.Equal(t, []call{{op: "void", hostname: "b.example.org", cert: linked}}, f.ops("void"))
			assert.Empty(t, f.ops("delete"), "no own leaf is deleted after a failed read")
			assert.Equal(t, recorded, f.record["a.example.org"], "a recorded hostname stays recorded")
			assert.Subset(t, out.Left, []cleanup.Left{
				{Zone: zoneName, Certificate: linked, Reason: cleanup.ReasonLeafLinked},
				{Zone: zoneName, Certificate: spare, Reason: cleanup.ReasonLeafLinked},
			})
			assert.Contains(t, out.Left, cleanup.Left{
				Zone: zoneName, Hostname: "a.example.org", Reason: cleanup.ReasonReadFailed, Err: errBoom,
			}, "the hostname is named with why, recorded or not, since the leaves it keeps are left")
			require.ErrorIs(t, out.Err, errBoom)
		})
	}
}

// TestClearNamesAnUnrecordedHostnameThatKeepsALeaf fails the read, then the void, of a served hostname the record
// doesn't name, while the zone holds an own leaf: what's left names the hostname with its reason and error, beside the
// leaf it keeps, and the failure still fails the outcome.
func TestClearNamesAnUnrecordedHostnameThatKeepsALeaf(t *testing.T) {
	for _, op := range []string{"read", "void"} {
		t.Run(op, func(t *testing.T) {
			f := newFakeZone(t)
			own := f.addCert(f.ca.Leaf(t, "eu-1", now.Add(20*day)), "shop.example.org")
			f.fail = func(c call) error {
				if c.op == op && c.hostname == "shop.example.org" {
					return errBoom
				}

				return nil
			}

			reason := cleanup.ReasonReadFailed

			if op == "void" {
				reason = cleanup.ReasonVoidFailed
			}

			out := f.clear("shop.example.org")

			assert.Equal(t, []cleanup.Left{
				{Zone: zoneName, Hostname: "shop.example.org", Reason: reason, Err: errBoom},
				{Zone: zoneName, Certificate: own, Reason: cleanup.ReasonLeafLinked},
			}, out.Left)
			require.ErrorIs(t, out.Err, errBoom)
			assert.Empty(t, f.ops("delete"), "the leaf it may point at is kept")
		})
	}
}

// TestClearUnrecordedReadFailureWithNoOwnLeaf fails the read of a served hostname the record doesn't name in a zone
// that holds no own leaf: nothing of this cluster's can be left there, so nothing is, while the failure still fails the
// outcome.
func TestClearUnrecordedReadFailureWithNoOwnLeaf(t *testing.T) {
	f := newFakeZone(t)
	f.addCert(f.sibling.Leaf(t, "us-1", now.Add(20*day)), "shop.example.org")
	f.fail = func(c call) error {
		if c.op == "read" {
			return errBoom
		}

		return nil
	}

	out := f.clear("shop.example.org")

	assert.Empty(t, out.Left)
	require.ErrorIs(t, out.Err, errBoom)
}

// TestClearWithoutACertificateList still voids, but deletes and forgets nothing, since it can't tell its own leaves.
func TestClearWithoutACertificateList(t *testing.T) {
	f := newFakeZone(t)
	own := f.addOwnLeaf("old.example.org")
	f.fail = func(c call) error {
		if c.op == "list" {
			return errBoom
		}

		return nil
	}

	out := f.clear()

	assert.Equal(t, []call{{op: "void", hostname: "old.example.org", cert: own}}, f.ops("void"))
	assert.True(t, f.record["old.example.org"], "kept recorded while its leaves are unknown")
	assert.Empty(t, f.ops("delete"))
	assert.Equal(t, []cleanup.Left{{Zone: zoneName, Reason: cleanup.ReasonCertificateListFailed, Err: errBoom}},
		out.Left)
}

// TestClearKeepsAHostnameItCantForget voids the link but leaves the hostname recorded when the record write fails.
func TestClearKeepsAHostnameItCantForget(t *testing.T) {
	f := newFakeZone(t)
	f.addOwnLeaf("old.example.org")
	f.fail = func(c call) error {
		if c.op == "forget" {
			return errBoom
		}

		return nil
	}

	out := f.clear()

	assert.Len(t, f.ops("void"), 1)
	assert.Empty(t, f.certs, "the leaf nothing points at is deleted")
	assert.Equal(t, []cleanup.Left{
		{Zone: zoneName, Hostname: "old.example.org", Reason: cleanup.ReasonForgetFailed, Err: errBoom},
	}, out.Left)
}

// TestClearSkipsSettledHostnames settles a hostname, served or recorded, once it's voided or read pointing at no own
// leaf, and a later clearing doesn't read it again; one whose read or void failed isn't settled. A settled recorded
// hostname is forgotten once no own leaf is left.
func TestClearSkipsSettledHostnames(t *testing.T) {
	f := newFakeZone(t)
	f.addCert(f.sibling.Leaf(t, "us-1", now.Add(20*day)), "sibling.example.org", "recorded.example.org")
	own := f.addCert(f.ca.Leaf(t, "eu-1", now.Add(20*day)), "own.example.org", "stuck.example.org")
	served := []string{
		"sibling.example.org", "own.example.org", "unread.example.org", "stuck.example.org",
		"unlinked.example.org",
	}
	f.record["recorded.example.org"] = true
	f.fail = func(c call) error {
		if (c.op == "read" && c.hostname == "unread.example.org") ||
			(c.op == "void" && c.hostname == "stuck.example.org") {
			return errBoom
		}

		return nil
	}

	first := f.clear(served...)

	assert.Equal(t, map[string]bool{
		"sibling.example.org": true, "own.example.org": true, "unlinked.example.org": true,
		"recorded.example.org": true,
	}, first.Settled)
	assert.True(t, f.record["recorded.example.org"], "kept recorded while the own leaf is left")

	f.fail = nil
	f.calls = nil

	second := f.clearAgain(first.Settled, served...)

	var reads []string

	for _, c := range f.ops("read") {
		reads = append(reads, c.hostname)
	}

	assert.Equal(t, []string{"stuck.example.org", "unread.example.org"}, reads, "only what wasn't settled")
	assert.Equal(t, []call{{op: "void", hostname: "stuck.example.org", cert: own}}, f.ops("void"))
	assert.Equal(t, []call{{op: "forget", hostname: "recorded.example.org"}}, f.ops("forget"),
		"forgotten once the own leaf is deleted, without being read again")
	assert.Empty(t, second.Left)
	assert.Contains(t, second.Settled, "stuck.example.org")
	assert.Contains(t, second.Settled, "unread.example.org")
}

// TestClearCutShortIsNeverFinished ends the context after the first read, as a shutdown or a lost lease does: the
// outcome carries the context's error, so no caller takes the zone as cleared, and nothing is forgotten.
func TestClearCutShortIsNeverFinished(t *testing.T) {
	f := newFakeZone(t)
	f.addOwnLeaf("a.example.org", "b.example.org")

	ctx, cancel := context.WithCancel(t.Context())
	ctrl := gomock.NewController(t)

	cf := NewMockCloudflare(ctrl)
	cf.EXPECT().ListCertificates(gomock.Any(), zoneID).Return(f.certs, nil)
	cf.EXPECT().ReadHostname(gomock.Any(), zoneID, "a.example.org").DoAndReturn(
		func(context.Context, string, string) (cloudflare.Link, error) {
			cancel()

			return cloudflare.Link{Hostname: "a.example.org"}, nil
		})

	record := NewMockRecord(ctrl)
	record.EXPECT().Hostnames(zoneName).Return([]string{"a.example.org", "b.example.org"}).AnyTimes()

	out := cleanup.Clear(ctx, cleanup.Zone{
		Zone:       zone,
		Policy:     leaves.Policy{Name: "eu-1", Bundle: leavestest.Bundle(t, f.ca, f.sibling), RenewBefore: 10 * day},
		Cloudflare: cf,
		Record:     record,
		Logger:     slog.New(slog.DiscardHandler),
	})

	require.ErrorIs(t, out.Err, context.Canceled, "a clearing cut short never reads as finished")
}

// TestClearKeepsVoidedHostnamesRecordedUntilNoOwnLeafIsLeft voids a recorded hostname but can't delete the own leaf it
// pointed at: the hostname stays recorded, so the zone stays covered. A retry clearing doesn't read it again, deletes
// the leaf and only then forgets it.
func TestClearKeepsVoidedHostnamesRecordedUntilNoOwnLeafIsLeft(t *testing.T) {
	f := newFakeZone(t)
	own := f.addOwnLeaf("old.example.org")
	f.fail = func(c call) error {
		if c.op == "delete" {
			return errBoom
		}

		return nil
	}

	first := f.clear()

	assert.Equal(t, []call{{op: "void", hostname: "old.example.org", cert: own}}, f.ops("void"))
	assert.True(t, f.record["old.example.org"], "kept recorded while the leaf is left")
	assert.Empty(t, f.ops("forget"))
	assert.Equal(t, []cleanup.Left{{Zone: zoneName, Certificate: own, Reason: cleanup.ReasonLeafLinked, Err: errBoom}},
		first.Left, "the leaf is what's left")
	assert.Equal(t, map[string]bool{"old.example.org": true}, first.Settled)

	f.fail = nil
	f.calls = nil

	second := f.clearAgain(first.Settled)

	assert.Equal(t, []call{{op: "list"}, {op: "delete", cert: own}, {op: "forget", hostname: "old.example.org"}},
		f.calls, "no read of the settled recorded hostname; forgotten once the leaf is deleted")
	assert.Empty(t, f.record)
	assert.Empty(t, second.Left)
}

// TestClearStopsOnceTheContextEnds makes no call after its context ends, as when the lease is lost or a signal stops
// the cleanup command.
func TestClearStopsOnceTheContextEnds(t *testing.T) {
	f := newFakeZone(t)
	f.addOwnLeaf("a.example.org", "b.example.org")

	ctx, cancel := context.WithCancel(t.Context())

	ctrl := gomock.NewController(t)
	cf := NewMockCloudflare(ctrl)
	cf.EXPECT().ListCertificates(gomock.Any(), zoneID).Return(slices.Clone(f.certs), nil)
	cf.EXPECT().ReadHostname(gomock.Any(), zoneID, "a.example.org").
		DoAndReturn(func(context.Context, string, string) (cloudflare.Link, error) {
			cancel()

			return cloudflare.Link{}, context.Canceled
		})

	record := NewMockRecord(ctrl)
	record.EXPECT().Hostnames(zoneName).Return([]string{"a.example.org", "b.example.org"})

	cleanup.Clear(ctx, cleanup.Zone{
		Zone:       zone,
		Policy:     leaves.Policy{Name: "eu-1", Bundle: leavestest.Bundle(t, f.ca)},
		Cloudflare: cf,
		Record:     record,
		Logger:     slog.New(slog.DiscardHandler),
	})
}

func TestServed(t *testing.T) {
	route := discovery.RouteRef{Kind: discovery.KindHTTPRoute, Namespace: "shop", Name: "web"}
	desired := discovery.Result{
		Zones: map[string]discovery.Zone{
			"example.com": {Hostnames: []discovery.Hostname{{Name: "api.example.com"}}},
			zoneName:      {Hostnames: []discovery.Hostname{{Name: "api.example.org"}}},
		},
		Skipped: []discovery.Skipped{
			{Hostname: "old.example.org", Reason: discovery.ReasonZoneClearing, Zone: zoneName, Route: route},
			{Hostname: "new.example.org", Reason: discovery.ReasonZoneNotAllowed, Zone: zoneName, Route: route},
			{Hostname: "*.example.org", Reason: discovery.ReasonWildcard, Route: route},
			{Hostname: "shop.example.net", Reason: discovery.ReasonNoZone, Route: route},
		},
	}

	assert.ElementsMatch(t, []string{"api.example.org", "old.example.org", "new.example.org"},
		cleanup.Served(desired, zoneName))
}
