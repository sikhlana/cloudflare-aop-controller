// Package cleanup clears this cluster's links and leaves from Cloudflare zones: a zone listed for clearing, for the
// leader, and every zone this cluster may have touched, for the cleanup command run before an uninstall.
package cleanup

//go:generate go tool mockgen -destination=mock_clear_test.go -package=cleanup_test . Cloudflare,Record

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/links"
)

// Cloudflare is Cloudflare's API as clearing uses it. internal/cloudflare's Client implements it, paced by the
// configured rate.
type Cloudflare interface {
	// ListCertificates returns every hostname certificate uploaded to the zone, with its PEM.
	ListCertificates(ctx context.Context, zoneID string) ([]cloudflare.Certificate, error)

	// ReadHostname reads a hostname's link; one with no association reads as unlinked, not as an error.
	ReadHostname(ctx context.Context, zoneID, hostname string) (cloudflare.Link, error)

	// WriteHostname writes one hostname's link.
	WriteHostname(ctx context.Context, zoneID string, w cloudflare.Write) error

	// Delete deletes a hostname certificate from the zone.
	Delete(ctx context.Context, zoneID, certificateID string) error
}

// Record is the record of the hostnames this cluster linked, as clearing uses it. internal/links' Record implements
// it.
type Record interface {
	// Hostnames returns the zone's recorded hostnames, sorted.
	Hostnames(zone string) []string

	// Remove forgets hostnames under zone, returning once the record no longer holds them.
	Remove(ctx context.Context, zone string, hostnames ...string) error
}

// Reason is why something of this cluster's is left in a zone.
type Reason int

const (
	// ReasonZoneListingFailed is a pass whose zone listing failed, so it wrote nothing.
	ReasonZoneListingFailed Reason = iota + 1

	// ReasonClusterUnreadable is a pass that couldn't read the trust bundle, the record or the routes, so it wrote
	// nothing.
	ReasonClusterUnreadable

	// ReasonZoneNotListed is a recorded zone the token no longer lists, whose hostnames stay recorded.
	ReasonZoneNotListed

	// ReasonCertificateListFailed is a zone whose certificates couldn't be listed, so none of its leaves was deleted.
	ReasonCertificateListFailed

	// ReasonReadFailed is a recorded hostname whose read failed.
	ReasonReadFailed

	// ReasonVoidFailed is a recorded hostname whose void failed.
	ReasonVoidFailed

	// ReasonForgetFailed is a hostname voided, or pointing at no own leaf, that the record couldn't forget.
	ReasonForgetFailed

	// ReasonLeafLinked is an own leaf a hostname still points at, or whose delete failed.
	ReasonLeafLinked
)

var reasons = map[Reason]string{
	ReasonZoneListingFailed:     "zone listing failed",
	ReasonClusterUnreadable:     "reading the cluster failed",
	ReasonZoneNotListed:         "zone not listed by the token",
	ReasonCertificateListFailed: "certificate list failed",
	ReasonReadFailed:            "read failed",
	ReasonVoidFailed:            "void failed",
	ReasonForgetFailed:          "forget failed",
	ReasonLeafLinked:            "leaf still linked, or its delete failed",
}

// String says why, as the logs do.
func (r Reason) String() string {
	return reasons[r]
}

// Left is one thing of this cluster's left in Cloudflare or the record: a zone, a recorded hostname, or an own leaf,
// with why and the error behind it, if any.
type Left struct {
	// Zone names the zone, or is empty for a pass that wrote nothing anywhere.
	Zone string

	// Hostname is set for a recorded hostname left.
	Hostname string

	// Certificate is set for an own leaf left.
	Certificate string

	Reason Reason
	Err    error
}

// Attrs are the thing left's log attributes: its reason, and its zone, hostname or certificate and error where it has
// them.
func (l Left) Attrs() []slog.Attr {
	attrs := []slog.Attr{slog.String("reason", l.Reason.String())}

	if l.Zone != "" {
		attrs = append(attrs, slog.String("zone", l.Zone))
	}

	if l.Hostname != "" {
		attrs = append(attrs, slog.String("hostname", l.Hostname))
	}

	if l.Certificate != "" {
		attrs = append(attrs, slog.String("certificate_id", l.Certificate))
	}

	if l.Err != nil {
		attrs = append(attrs, slog.String("error", l.Err.Error()))
	}

	return attrs
}

// Zone is one zone to clear, and what clearing it reads and writes through.
type Zone struct {
	Zone cloudflare.Zone

	// Served are the hostnames opted-in routes serve whose owning zone this is, read even when the record lacks them.
	Served []string

	// Settled are the hostnames an earlier clearing of the zone, in the same run or leadership, voided or read pointing
	// at no own leaf, as its Outcome returned them. A served hostname settled isn't read again unless the record names
	// it.
	Settled map[string]bool

	// Policy says which leaves are this cluster's own: its subject names the cluster and the bundle trusts it.
	Policy leaves.Policy

	Cloudflare Cloudflare
	Record     Record
	Logger     *slog.Logger
}

// Outcome is what clearing a zone did and what it left there.
type Outcome struct {
	// Left is what's left of this cluster's in the zone: a recorded hostname, an own leaf not being deleted, or the
	// zone itself when its certificates couldn't be listed.
	Left []Left

	// Progressed is set when the clearing voided, forgot or deleted anything.
	Progressed bool

	// DeleteFailed is set when a delete of an own leaf failed, as Cloudflare refuses while a void settles.
	DeleteFailed bool

	// Err joins the failures of every call but the deletes: the certificate list, reads, voids and forgets.
	Err error

	// Settled is the zone's Settled with the hostnames this clearing voided or read pointing at no own leaf added, for
	// the caller to pass to the zone's next clearing. A failed read or void never settles a hostname.
	Settled map[string]bool
}

// Clear clears one zone of this cluster's links and leaves. It lists the zone's certificates and picks out the own
// leaves; reads every hostname the record names in the zone and every one the routes serve there that no earlier
// clearing settled; voids, with enabled null, each link that points at an own leaf and isn't voided already; deletes
// each own leaf no hostname read still points at, unless Cloudflare lists it as pending deletion or deleted; and once
// the zone holds no own leaf other than those, forgets each recorded hostname voided or read pointing at no own leaf.
// Until then they stay recorded, so the zone stays covered across runs. A failed call stops nothing else: its hostname
// stays recorded and any leaf it points at is kept, every own leaf when a read failed, since that hostname may point at
// any. Every call carries ctx as it is, so the caller says whether they're change-driven or periodic. Once ctx ends,
// nothing more is called, and the outcome's Err carries ctx's cause, so a clearing cut short never reads as finished.
func Clear(ctx context.Context, z Zone) Outcome {
	c := &clearing{Zone: z, log: z.Logger.With(slog.String("zone", z.Zone.Name)), pointed: map[string]bool{}}

	c.out.Settled = maps.Clone(z.Settled)

	if c.out.Settled == nil {
		c.out.Settled = map[string]bool{}
	}

	c.clear(ctx, z.Record.Hostnames(z.Zone.Name))

	if ctx.Err() != nil {
		c.out.Err = errors.Join(c.out.Err, context.Cause(ctx))
	}

	return c.out
}

// clear runs the clearing's steps, stopping once ctx ends.
func (c *clearing) clear(ctx context.Context, recorded []string) {
	certs, listErr := c.Cloudflare.ListCertificates(ctx, c.Zone.Zone.ID)
	if listErr != nil {
		c.fail(Left{Reason: ReasonCertificateListFailed}, listErr)
	} else {
		c.own = map[string]bool{}

		for _, l := range c.ownLeaves(certs) {
			c.own[l.ID] = true

			if !deleting(l) {
				c.live++
			}
		}
	}

	toRead := map[string]bool{}

	for _, h := range append(slices.Clone(recorded), c.Served...) {
		if !c.out.Settled[h] {
			toRead[h] = true
		}
	}

	for _, h := range slices.Sorted(maps.Keys(toRead)) {
		if ctx.Err() != nil {
			return
		}

		c.hostname(ctx, h, slices.Contains(recorded, h))
	}

	if listErr == nil {
		c.deleteThenForget(ctx, certs, recorded)
	}
}

// deleteThenForget deletes the own leaves among certs no hostname points at and, once none is left, forgets the
// settled recorded hostnames.
func (c *clearing) deleteThenForget(ctx context.Context, certs []cloudflare.Certificate, recorded []string) {
	gone := true

	for _, l := range c.ownLeaves(certs) {
		if ctx.Err() != nil {
			return
		}

		gone = c.leaf(ctx, l) && gone
	}

	if !gone {
		return
	}

	for _, h := range recorded {
		if ctx.Err() != nil {
			return
		}

		if c.out.Settled[h] {
			c.forget(ctx, h)
		}
	}
}

// Served returns the hostnames opted-in routes serve whose owning zone is zone, desired there or skipped because the
// zone isn't managed or is listed for clearing.
func Served(desired discovery.Result, zone string) []string {
	var out []string

	for _, h := range desired.Zones[zone].Hostnames {
		out = append(out, h.Name)
	}

	for _, s := range desired.Skipped {
		if s.Zone == zone {
			out = append(out, s.Hostname)
		}
	}

	return out
}

// clearing is one zone's clearing in progress.
type clearing struct {
	Zone

	log *slog.Logger
	out Outcome

	// own holds the own leaves' IDs, nil when the certificates couldn't be listed, and live counts those Cloudflare isn't
	// deleting; pointed holds the certificates a hostname read still points at; unread is set once a read fails.
	own     map[string]bool
	live    int
	pointed map[string]bool
	unread  bool
}

// hostname reads one hostname and voids its link when it points at an own leaf, settling it once it's voided or read
// pointing at no own leaf. A failed read or void leaves the hostname, named with why, when the record names it or the
// zone may hold an own leaf the failure keeps: one Cloudflare isn't deleting, or any while the certificates are
// unlisted. Otherwise nothing of this cluster's is left by it, and the failure only fails the outcome.
func (c *clearing) hostname(ctx context.Context, hostname string, recorded bool) {
	left := func(reason Reason, err error) {
		if recorded || c.own == nil || c.live > 0 {
			c.fail(Left{Hostname: hostname, Reason: reason}, err)
		} else {
			c.out.Err = errors.Join(c.out.Err, err)
		}
	}

	link, err := c.Cloudflare.ReadHostname(ctx, c.Zone.Zone.ID, hostname)
	if err != nil {
		c.unread = true

		left(ReasonReadFailed, err)

		return
	}

	c.log.DebugContext(ctx, "read hostname", slog.String("hostname", hostname),
		slog.String("certificate_id", link.CertificateID), slog.String("status", string(link.Status)))

	// An undesired link's action doesn't depend on the time: it's Void when the link points at an own leaf, else Forget.
	switch {
	case links.Decide(link, false, c.Policy, nil, time.Time{}) == links.Void:
		err = c.Cloudflare.WriteHostname(ctx, c.Zone.Zone.ID, cloudflare.Write{
			Hostname:      hostname,
			CertificateID: link.CertificateID,
			Void:          true,
		})
		if err != nil {
			c.pointed[link.CertificateID] = true

			left(ReasonVoidFailed, err)

			return
		}

		c.out.Progressed = true
		c.out.Settled[hostname] = true
		c.log.InfoContext(ctx, "voided hostname", slog.String("hostname", hostname),
			slog.String("certificate_id", link.CertificateID))
	case link.Linked && link.Enabled != cloudflare.EnabledNull:
		c.pointed[link.CertificateID] = true

		// It points at a certificate the listing shows isn't an own leaf.
		if c.own != nil && !c.own[link.CertificateID] {
			c.out.Settled[hostname] = true
		}
	default:
		c.out.Settled[hostname] = true
	}
}

// forget drops a settled hostname from the record, once the zone holds no own leaf.
func (c *clearing) forget(ctx context.Context, hostname string) {
	if err := c.Record.Remove(ctx, c.Zone.Zone.Name, hostname); err != nil {
		c.fail(Left{Hostname: hostname, Reason: ReasonForgetFailed}, err)

		return
	}

	c.out.Progressed = true
	c.log.DebugContext(ctx, "forgot hostname", slog.String("hostname", hostname))
}

// leaf deletes an own leaf no hostname points at, unless Cloudflare is deleting it already, and reports whether it's
// gone: deleted now, or being deleted.
func (c *clearing) leaf(ctx context.Context, l cloudflare.Certificate) bool {
	if deleting(l) {
		return true
	}

	if c.pointed[l.ID] || c.unread {
		c.out.Left = append(c.out.Left, Left{Zone: c.Zone.Zone.Name, Certificate: l.ID, Reason: ReasonLeafLinked})

		return false
	}

	if err := c.Cloudflare.Delete(ctx, c.Zone.Zone.ID, l.ID); err != nil {
		c.out.DeleteFailed = true
		c.out.Left = append(c.out.Left, Left{
			Zone: c.Zone.Zone.Name, Certificate: l.ID, Reason: ReasonLeafLinked, Err: err,
		})

		return false
	}

	c.out.Progressed = true
	c.log.InfoContext(ctx, "deleted leaf", slog.String("certificate_id", l.ID))

	return true
}

// ownLeaves returns this cluster's leaves among certs, by ID.
func (c *clearing) ownLeaves(certs []cloudflare.Certificate) []cloudflare.Certificate {
	var out []cloudflare.Certificate

	for _, cert := range certs {
		if parsed, err := leaves.ParseCertificate(cert.PEM); err == nil && c.Policy.Owned(parsed) {
			out = append(out, cert)
		}
	}

	slices.SortFunc(out, func(a, b cloudflare.Certificate) int { return strings.Compare(a.ID, b.ID) })

	return out
}

// deleting reports whether Cloudflare lists a certificate as pending deletion or deleted, a status a deleted one never
// moves on from.
func deleting(l cloudflare.Certificate) bool {
	return l.Status == cloudflare.StatusPendingDeletion || l.Status == cloudflare.StatusDeleted
}

// fail records what's left in the zone and the error behind it.
func (c *clearing) fail(left Left, err error) {
	left.Zone, left.Err = c.Zone.Zone.Name, err
	c.out.Left = append(c.out.Left, left)
	c.out.Err = errors.Join(c.out.Err, err)
}
