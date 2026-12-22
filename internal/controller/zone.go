package controller

import (
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/links"
)

// errNoLeaf is a claim with no own leaf to link to and none that can be uploaded.
var errNoLeaf = errors.New("no leaf can take the hostname")

const (
	// maxCertificates is the most hostname certificates Cloudflare holds per zone.
	maxCertificates = 10

	// maxHostnamesPerLeaf is the most hostnames Cloudflare links to one certificate.
	maxHostnamesPerLeaf = 100

	// minRequeue is the soonest a reconcile asks to come back, when work is already due.
	minRequeue = time.Second
)

// leaf is a certificate in the zone, parsed when it can be.
type leaf struct {
	cloudflare.Certificate

	cert *x509.Certificate
}

// zoneView is what the leader knows of a zone between reconciles. Only the zone's own reconcile touches it, and the
// workqueue never runs one zone twice at once.
type zoneView struct {
	// certs are the zone's certificates as last listed, with this cluster's uploads and deletes since.
	certs []*leaf

	// links is each desired or recorded hostname's last read link, or its link as last written.
	links map[string]cloudflare.Link

	// adopted holds when each adopted link was last read.
	adopted map[string]time.Time

	// undesired holds when each recorded hostname was first seen undesired.
	undesired map[string]time.Time

	// deploying holds when each own link not yet active was last read or written.
	deploying map[string]time.Time

	// complete is set once a full resync has read every hostname this leadership; resyncedAt is when the last one did.
	complete   bool
	resyncedAt time.Time

	// fullReported and stalledReported are set while a full zone is reported; noted holds the certificates reported.
	fullReported    bool
	stalledReported bool
	noted           map[string]bool
}

func newZoneView() *zoneView {
	return &zoneView{
		links:     map[string]cloudflare.Link{},
		adopted:   map[string]time.Time{},
		undesired: map[string]time.Time{},
		deploying: map[string]time.Time{},
		noted:     map[string]bool{},
	}
}

// zoneRun is one reconcile of a zone.
type zoneRun struct {
	r        *Reconciler
	zone     cloudflare.Zone
	cf       Cloudflare
	view     *zoneView
	log      *slog.Logger
	now      time.Time
	policy   leaves.Policy
	ca       *leaves.CA
	desired  map[string]discovery.Hostname
	recorded map[string]bool
	gateways []types.NamespacedName

	// pending holds desired hostnames left unlinked for want of a leaf; full and stalled are set when a claim or a
	// rotation needed an upload into a zone holding maxCertificates; cycle is the longest re-check cycle seen.
	pending map[string]bool
	full    bool
	stalled bool
	cycle   time.Duration
}

func (r *Reconciler) newRun(zone cloudflare.Zone, desired discovery.Result, bundle leaves.Bundle, ca *leaves.CA,
	now time.Time,
) *zoneRun {
	z := &zoneRun{
		r:       r,
		zone:    zone,
		cf:      &metered{next: r.cloudflare, calls: r.metrics.calls, zone: zone.Name},
		view:    r.view(zone.Name),
		log:     r.logger.With(slog.String("zone", zone.Name)),
		now:     now,
		policy:  leaves.Policy{Name: r.name, Bundle: bundle, RenewBefore: r.leaves.RenewBefore},
		ca:      ca,
		desired: map[string]discovery.Hostname{},
		pending: map[string]bool{},
	}

	gateways := map[types.NamespacedName]bool{}

	for _, h := range desired.Zones[zone.Name].Hostnames {
		z.desired[h.Name] = h

		for _, gw := range h.Gateways {
			gateways[gw] = true
		}
	}

	z.gateways = slices.SortedFunc(maps.Keys(gateways), compareNames)

	return z
}

// reconcile runs the zone's work in order, stopping at the first failure: the certificate list when a resync is due,
// each hostname that needs reading, surplus and rotated-out leaves, then the zone's one rotation.
func (z *zoneRun) reconcile(ctx context.Context) (reconcile.Result, error) {
	z.recorded = map[string]bool{}

	for _, h := range z.r.record.Hostnames(z.zone.Name) {
		z.recorded[h] = true
	}

	z.trackUndesired()

	resync := !z.view.complete || !z.now.Before(z.view.resyncedAt.Add(z.r.timing.ResyncInterval))

	if resync {
		if err := z.listCertificates(ctx); err != nil {
			return reconcile.Result{}, err
		}
	}

	if err := z.handleHostnames(ctx, resync); err != nil {
		return reconcile.Result{}, err
	}

	if resync {
		z.view.resyncedAt = z.now
	}

	if err := z.deleteUnused(ctx); err != nil {
		return reconcile.Result{}, err
	}

	if err := z.rotate(ctx); err != nil {
		return reconcile.Result{}, err
	}

	z.reportZone(ctx)

	return reconcile.Result{RequeueAfter: z.requeueAfter()}, nil
}

// trackUndesired starts the void clock for each recorded hostname that stopped being desired, stops it for one desired
// again, and drops from the view hostnames neither desired nor recorded, such as an adopted hostname no longer served.
func (z *zoneRun) trackUndesired() {
	for h := range z.recorded {
		_, desired := z.desired[h]
		_, tracked := z.view.undesired[h]

		if !desired && !tracked {
			z.view.undesired[h] = z.now
		}
	}

	for h := range z.view.undesired {
		if _, ok := z.desired[h]; ok || !z.recorded[h] {
			delete(z.view.undesired, h)
		}
	}

	for h := range z.view.links {
		if _, ok := z.desired[h]; !ok && !z.recorded[h] {
			z.drop(h)
		}
	}
}

func (z *zoneRun) listCertificates(ctx context.Context) error {
	certs, err := z.cf.ListCertificates(cloudflare.Periodic(ctx), z.zone.ID)
	if err != nil {
		return err
	}

	z.view.certs = z.view.certs[:0]

	for _, c := range certs {
		l := &leaf{Certificate: c}

		if cert, parseErr := leaves.ParseCertificate(c.PEM); parseErr == nil {
			l.cert = cert
		}

		z.view.certs = append(z.view.certs, l)
	}

	return nil
}

// handleHostnames reads and acts on each hostname that needs it. The first resync of a leadership reads every hostname
// before acting on any, so claims see how full each leaf is; it then re-reads each hostname it writes. Later
// reconciles read each hostname just before acting on it, against the view's counts.
func (z *zoneRun) handleHostnames(ctx context.Context, resync bool) error {
	if !z.view.complete {
		names := z.known()

		for _, h := range names {
			if _, err := z.read(ctx, h, true); err != nil {
				return err
			}
		}

		z.view.complete = true

		for _, h := range names {
			if err := z.settle(ctx, h); err != nil {
				return err
			}
		}

		return nil
	}

	for _, item := range z.toRead(resync) {
		if err := z.handle(ctx, item.hostname, item.periodic, nil); err != nil {
			return err
		}
	}

	return nil
}

// known returns every desired and recorded hostname, sorted.
func (z *zoneRun) known() []string {
	names := maps.Clone(z.recorded)

	for h := range z.desired {
		names[h] = true
	}

	return slices.Sorted(maps.Keys(names))
}

type readItem struct {
	hostname string
	periodic bool
}

// toRead returns the hostnames this reconcile reads, change-driven ones first: on a resync every desired and recorded
// hostname; otherwise each newly desired hostname, each void due, each link written and not yet active whose poll is
// due, each pending hostname when a leaf could now take it, and each adopted link whose re-check is due.
func (z *zoneRun) toRead(resync bool) []readItem {
	if resync {
		var items []readItem

		for _, h := range z.known() {
			items = append(items, readItem{hostname: h, periodic: true})
		}

		return items
	}

	changed := map[string]bool{}
	placeable := z.placeable()

	for h := range z.desired {
		link, ok := z.view.links[h]

		switch {
		case !ok:
			changed[h] = true
		case placeable && z.decide(h, link).Writes():
			changed[h] = true
		}
	}

	for h := range z.view.undesired {
		if z.voidDue(h) {
			changed[h] = true
		}
	}

	for h, at := range z.view.deploying {
		if !z.now.Before(at.Add(z.r.poll)) {
			changed[h] = true
		}
	}

	var items []readItem

	for _, h := range slices.Sorted(maps.Keys(changed)) {
		items = append(items, readItem{hostname: h})
	}

	for _, h := range slices.Sorted(maps.Keys(z.view.adopted)) {
		if !changed[h] && !z.now.Before(z.view.adopted[h].Add(z.r.timing.AdoptedRecheckInterval)) {
			items = append(items, readItem{hostname: h, periodic: true})
		}
	}

	return items
}

// read reads a hostname's link into the view.
func (z *zoneRun) read(ctx context.Context, hostname string, periodic bool) (cloudflare.Link, error) {
	readCtx := ctx

	if periodic {
		readCtx = cloudflare.Periodic(ctx)
	}

	link, err := z.cf.ReadHostname(readCtx, z.zone.ID, hostname)
	if err != nil {
		return cloudflare.Link{}, err
	}

	z.view.links[hostname] = link

	if z.ownCurrent(link) && link.Status != cloudflare.StatusActive {
		z.view.deploying[hostname] = z.now
	} else {
		delete(z.view.deploying, hostname)
	}

	z.log.DebugContext(ctx, "read hostname", slog.String("hostname", hostname),
		slog.String("certificate_id", link.CertificateID), slog.String("status", string(link.Status)))

	return link, nil
}

// handle reads hostname and acts on that read.
func (z *zoneRun) handle(ctx context.Context, hostname string, periodic bool, repointTo *leaf) error {
	link, err := z.read(ctx, hostname, periodic)
	if err != nil {
		return err
	}

	return z.act(ctx, hostname, link, repointTo)
}

// settle acts on a hostname's last read, reading it again first when the action writes, so every write follows a read
// of its own hostname.
func (z *zoneRun) settle(ctx context.Context, hostname string) error {
	link := z.view.links[hostname]

	action := z.decide(hostname, link)

	if action.Writes() && (action != links.Void || z.voidDue(hostname)) {
		return z.handle(ctx, hostname, false, nil)
	}

	return z.act(ctx, hostname, link, nil)
}

func (z *zoneRun) decide(hostname string, link cloudflare.Link) links.Action {
	_, desired := z.desired[hostname]

	return links.Decide(link, desired, z.policy, z.ca, z.now)
}

// act carries out what a read of hostname's link decides. repointTo, during the zone's rotation, is where an own link
// to the stale leaf goes.
func (z *zoneRun) act(ctx context.Context, hostname string, link cloudflare.Link, repointTo *leaf) error {
	action := z.decide(hostname, link)

	if action != links.Adopt {
		delete(z.view.adopted, hostname)
	}

	switch action {
	case links.Keep, links.AwaitRotation:
		if action == links.AwaitRotation && repointTo != nil {
			return z.link(ctx, hostname, repointTo, "repointed hostname to the rotation's new leaf")
		}

		return z.ensureRecorded(ctx, hostname)
	case links.Adopt:
		if last, ok := z.view.adopted[hostname]; ok {
			z.cycle = max(z.cycle, z.now.Sub(last))
		}

		z.view.adopted[hostname] = z.now

		return z.forget(ctx, hostname)
	case links.Claim, links.Rewrite:
		target, err := z.target(ctx, link, action)

		if errors.Is(err, errNoLeaf) {
			z.pending[hostname] = true

			return nil
		}

		if err != nil {
			return err
		}

		verb := "claimed hostname"

		if action == links.Rewrite {
			verb = "rewrote hostname's failed link"
		}

		return z.link(ctx, hostname, target, verb)
	case links.Void:
		if !z.voidDue(hostname) {
			return nil
		}

		return z.void(ctx, hostname, link)
	case links.Forget:
		z.drop(hostname)

		return z.forget(ctx, hostname)
	}

	return nil
}

// link records hostname, then writes its link to target, enabled.
func (z *zoneRun) link(ctx context.Context, hostname string, target *leaf, msg string) error {
	if err := z.ensureRecorded(ctx, hostname); err != nil {
		return err
	}

	if err := z.cf.WriteHostname(
		ctx,
		z.zone.ID,
		cloudflare.Write{Hostname: hostname, CertificateID: target.ID},
	); err != nil {
		return err
	}

	z.view.links[hostname] = cloudflare.Link{
		Hostname:       hostname,
		Linked:         true,
		CertificateID:  target.ID,
		CertificatePEM: target.PEM,
		Enabled:        cloudflare.EnabledTrue,
		Status:         cloudflare.StatusPendingDeployment,
		ExpiresOn:      target.ExpiresOn,
	}
	z.view.deploying[hostname] = z.now
	delete(z.pending, hostname)

	z.log.InfoContext(ctx, msg, slog.String("hostname", hostname), slog.String("certificate_id", target.ID))

	return nil
}

// void writes enabled null to an undesired own link, then forgets the hostname.
func (z *zoneRun) void(ctx context.Context, hostname string, link cloudflare.Link) error {
	err := z.cf.WriteHostname(ctx, z.zone.ID, cloudflare.Write{
		Hostname:      hostname,
		CertificateID: link.CertificateID,
		Void:          true,
	})
	if err != nil {
		return err
	}

	z.drop(hostname)
	z.log.InfoContext(ctx, "voided hostname", slog.String("hostname", hostname),
		slog.String("certificate_id", link.CertificateID))

	return z.forget(ctx, hostname)
}

func (z *zoneRun) ensureRecorded(ctx context.Context, hostname string) error {
	if z.recorded[hostname] {
		return nil
	}

	if err := z.r.record.Add(ctx, z.zone.Name, hostname); err != nil {
		return fmt.Errorf("recording %s: %w", hostname, err)
	}

	z.recorded[hostname] = true

	return nil
}

// forget drops hostname from the record, if it's there.
func (z *zoneRun) forget(ctx context.Context, hostname string) error {
	if !z.recorded[hostname] {
		return nil
	}

	if err := z.r.record.Remove(ctx, z.zone.Name, hostname); err != nil {
		return fmt.Errorf("forgetting %s: %w", hostname, err)
	}

	delete(z.recorded, hostname)
	delete(z.view.undesired, hostname)

	return nil
}

// drop removes hostname from the view.
func (z *zoneRun) drop(hostname string) {
	delete(z.view.links, hostname)
	delete(z.view.adopted, hostname)
	delete(z.view.deploying, hostname)
	delete(z.view.undesired, hostname)
}

func (z *zoneRun) voidDue(hostname string) bool {
	since, ok := z.view.undesired[hostname]

	return ok && !z.now.Before(since.Add(z.r.timing.AdoptedRecheckInterval))
}

// target returns the own leaf a claim or rewrite links to: for a rewrite, the leaf it pointed at when that's current;
// otherwise the first current own leaf with room, or a new leaf. It returns errNoLeaf when there's none and none can
// be uploaded: the CA can't mint, or the zone is full.
func (z *zoneRun) target(ctx context.Context, link cloudflare.Link, action links.Action) (*leaf, error) {
	if action == links.Rewrite {
		if l := z.leaf(link.CertificateID); l != nil && z.current(l) {
			return l, nil
		}
	}

	if l := z.withRoom(1); l != nil {
		return l, nil
	}

	if z.ca == nil {
		return nil, errNoLeaf
	}

	if len(z.view.certs) >= maxCertificates {
		z.full = true

		return nil, errNoLeaf
	}

	return z.upload(ctx)
}

// upload mints a leaf with the usable CA and uploads it.
func (z *zoneRun) upload(ctx context.Context) (*leaf, error) {
	minted, err := z.ca.Mint(z.r.name, z.r.leaves.Lifetime, z.now)
	if err != nil {
		return nil, fmt.Errorf("minting a leaf: %w", err)
	}

	cert, err := z.cf.Upload(ctx, z.zone.ID, minted.CertificatePEM, minted.PrivateKeyPEM)
	if err != nil {
		return nil, err
	}

	l := &leaf{Certificate: cert, cert: minted.Certificate}
	l.PEM = cmp.Or(l.PEM, minted.CertificatePEM)
	z.view.certs = append(z.view.certs, l)

	z.log.InfoContext(ctx, "uploaded leaf", slog.String("certificate_id", l.ID),
		slog.Time("expires", minted.Certificate.NotAfter))

	return l, nil
}

// deleteUnused deletes each own leaf no known hostname points at, except a rotation's target, and except a stale leaf
// while an own link is still deploying, since its hostnames may have been repointed and not be active yet. Without a
// usable CA it deletes nothing, since nothing could replace what it deletes.
func (z *zoneRun) deleteUnused(ctx context.Context) error {
	if z.ca == nil {
		return nil
	}

	target := z.rotationTarget()
	deploying := z.anyDeploying()

	for _, l := range z.ownLeaves() {
		if z.count(l.ID) > 0 || l == target {
			continue
		}

		stale := z.stale(l)

		if stale && deploying {
			continue
		}

		if err := z.cf.Delete(ctx, z.zone.ID, l.ID); err != nil {
			return err
		}

		z.view.certs = slices.DeleteFunc(z.view.certs, func(c *leaf) bool { return c == l })

		msg := "deleted surplus leaf"

		if stale {
			msg = "deleted rotated-out leaf"
		}

		z.log.InfoContext(ctx, msg, slog.String("certificate_id", l.ID))
	}

	return nil
}

// rotate takes the zone's one rotation a step: while a rotated-out leaf waits for deletion nothing starts; otherwise
// the stale own leaf hostnames point at that expires first has them repointed to a current leaf with room for them
// all, uploaded when there's none and the zone has a free slot.
func (z *zoneRun) rotate(ctx context.Context) error {
	if z.ca == nil {
		return nil
	}

	if slices.ContainsFunc(z.ownLeaves(), func(l *leaf) bool { return z.stale(l) && z.count(l.ID) == 0 }) {
		return nil
	}

	old := z.rotating()

	if old == nil {
		return nil
	}

	hostnames := z.pointingAt(old.ID)

	target := z.withRoom(len(hostnames))

	if target == nil {
		if len(z.view.certs) >= maxCertificates {
			z.stalled = true

			return nil
		}

		var err error

		if target, err = z.upload(ctx); err != nil {
			return err
		}
	}

	z.log.InfoContext(ctx, "rotating leaf", slog.String("certificate_id", old.ID),
		slog.String("target_certificate_id", target.ID), slog.Int("hostnames", len(hostnames)))

	for _, h := range hostnames {
		if err := z.handle(ctx, h, false, target); err != nil {
			return err
		}
	}

	return nil
}

// rotating returns the stale own leaf hostnames point at that expires first, or nil.
func (z *zoneRun) rotating() *leaf {
	if z.ca == nil {
		return nil
	}

	for _, l := range z.byExpiry(z.ownLeaves()) {
		if z.stale(l) && z.count(l.ID) > 0 {
			return l
		}
	}

	return nil
}

// rotationTarget returns the leaf the rotation in progress repoints to, or nil.
func (z *zoneRun) rotationTarget() *leaf {
	old := z.rotating()

	if old == nil {
		return nil
	}

	return z.withRoom(z.count(old.ID))
}

// withRoom returns the first current own leaf with room for n more hostnames, oldest first.
func (z *zoneRun) withRoom(n int) *leaf {
	for _, l := range z.ownLeaves() {
		if z.current(l) && z.count(l.ID)+n <= maxHostnamesPerLeaf {
			return l
		}
	}

	return nil
}

// placeable reports whether a pending hostname could be linked now: a current own leaf has room, or a leaf can be
// uploaded.
func (z *zoneRun) placeable() bool {
	return z.withRoom(1) != nil || (z.ca != nil && len(z.view.certs) < maxCertificates)
}

// anyDeploying reports whether an own link to a current leaf isn't active yet.
func (z *zoneRun) anyDeploying() bool {
	for _, link := range z.view.links {
		if z.ownCurrent(link) && link.Status != cloudflare.StatusActive {
			return true
		}
	}

	return false
}

// ownCurrent reports whether a link is enabled and points at a current own leaf.
func (z *zoneRun) ownCurrent(link cloudflare.Link) bool {
	if !link.Linked || link.Enabled != cloudflare.EnabledTrue {
		return false
	}

	l := z.leaf(link.CertificateID)

	return l != nil && z.owned(l) && z.current(l)
}

// count returns how many known hostnames point at a certificate.
func (z *zoneRun) count(id string) int {
	n := 0

	for _, link := range z.view.links {
		if points(link, id) {
			n++
		}
	}

	return n
}

// pointingAt returns the known hostnames that point at a certificate, sorted.
func (z *zoneRun) pointingAt(id string) []string {
	var out []string

	for h, link := range z.view.links {
		if points(link, id) {
			out = append(out, h)
		}
	}

	slices.Sort(out)

	return out
}

// points reports whether a link holds a certificate: linked and not voided.
func points(link cloudflare.Link, id string) bool {
	return link.Linked && link.Enabled != cloudflare.EnabledNull && link.CertificateID == id
}

func (z *zoneRun) leaf(id string) *leaf {
	for _, l := range z.view.certs {
		if l.ID == id {
			return l
		}
	}

	return nil
}

// ownLeaves returns this cluster's leaves in the zone, oldest first.
func (z *zoneRun) ownLeaves() []*leaf {
	var out []*leaf

	for _, l := range z.view.certs {
		if z.owned(l) {
			out = append(out, l)
		}
	}

	slices.SortStableFunc(out, func(a, b *leaf) int {
		return cmp.Or(a.cert.NotBefore.Compare(b.cert.NotBefore), strings.Compare(a.ID, b.ID))
	})

	return out
}

// byExpiry returns ls sorted by expiry, earliest first.
func (*zoneRun) byExpiry(ls []*leaf) []*leaf {
	out := slices.Clone(ls)

	slices.SortStableFunc(out, func(a, b *leaf) int {
		return cmp.Or(a.cert.NotAfter.Compare(b.cert.NotAfter), strings.Compare(a.ID, b.ID))
	})

	return out
}

func (z *zoneRun) owned(l *leaf) bool {
	return l.cert != nil && z.policy.Owned(l.cert)
}

// stale reports whether an own leaf needs replacing by the current CA.
func (z *zoneRun) stale(l *leaf) bool {
	return z.ca != nil && z.policy.Stale(l.cert, *z.ca, z.now)
}

// current reports whether an own leaf may take hostnames: not stale or, without a usable CA, not expired.
func (z *zoneRun) current(l *leaf) bool {
	if z.ca == nil {
		return z.now.Before(l.cert.NotAfter)
	}

	return !z.stale(l)
}

// linkedActive reports whether a desired hostname's last read link is enabled, active and kept or adopted.
func (z *zoneRun) linkedActive(hostname string) bool {
	link, ok := z.view.links[hostname]

	if !ok || link.Status != cloudflare.StatusActive {
		return false
	}

	switch z.decide(hostname, link) {
	case links.Keep, links.AwaitRotation, links.Adopt:
		return true
	case links.Rewrite, links.Claim, links.Void, links.Forget:
		return false
	}

	return false
}

// reportZone reports, once each until it changes, a zone too full for a claim or a rotation, each expired sibling
// certificate, and each certificate that names this cluster but no CA in the bundle signed.
func (z *zoneRun) reportZone(ctx context.Context) {
	switch {
	case z.full && !z.view.fullReported:
		var gateways []types.NamespacedName

		for h := range z.pending {
			gateways = append(gateways, z.desired[h].Gateways...)
		}

		slices.SortFunc(gateways, compareNames)
		gateways = slices.Compact(gateways)

		z.log.WarnContext(ctx, "the zone has no free certificate slot; hostnames wait unlinked",
			slog.Int("pending", len(z.pending)))
		z.r.warnGateways(gateways, "ZoneFull", "Mint",
			"zone %s holds %d hostname certificates, so %d hostnames wait unlinked; nothing is deleted to make room",
			z.zone.Name, maxCertificates, len(z.pending))
	case !z.full && len(z.pending) == 0:
		z.view.fullReported = false
	}

	if z.full {
		z.view.fullReported = true
	}

	switch {
	case z.stalled && !z.view.stalledReported:
		z.log.WarnContext(ctx, "the zone has no free certificate slot for a rotation; the old leaf stays linked")
		z.r.warnGateways(z.gateways, "ZoneFull", "Rotate",
			"zone %s holds %d hostname certificates, so a stale leaf can't be rotated and stays linked; nothing is "+
				"deleted to make room", z.zone.Name, maxCertificates)
	case !z.stalled:
		z.view.stalledReported = false
	}

	if z.stalled {
		z.view.stalledReported = true
	}

	for _, l := range z.view.certs {
		if l.cert == nil || z.view.noted[l.ID] {
			continue
		}

		switch {
		case z.policy.Trusted(l.cert) && !z.owned(l) && !z.now.Before(l.cert.NotAfter):
			z.view.noted[l.ID] = true
			z.log.WarnContext(ctx, "the zone holds an expired sibling certificate; it is never deleted",
				slog.String("certificate_id", l.ID), slog.Time("expired", l.cert.NotAfter))
			z.r.warnGateways(z.gateways, "SiblingCertificateExpired", "Link",
				"zone %s holds a sibling cluster's certificate that expired at %s; it pins a certificate slot and is "+
					"never deleted", z.zone.Name, l.cert.NotAfter.UTC().Format(time.RFC3339))
		case l.cert.Subject.CommonName == string(z.r.name) && !z.policy.Trusted(l.cert):
			z.view.noted[l.ID] = true
			z.log.WarnContext(
				ctx,
				"a certificate names this cluster but no CA in the bundle signed it; leaving it as it is",
				slog.String("certificate_id", l.ID),
			)
		}
	}
}

// requeueAfter returns how long until the zone's next timed work: the resync, an adopted re-check, a void, a poll of a
// link not yet active, or the renewal point of an own leaf the current CA outlives.
func (z *zoneRun) requeueAfter() time.Duration {
	next := z.view.resyncedAt.Add(z.r.timing.ResyncInterval)

	earlier := func(t time.Time) {
		if t.Before(next) {
			next = t
		}
	}

	for _, at := range z.view.adopted {
		earlier(at.Add(z.r.timing.AdoptedRecheckInterval))
	}

	for _, since := range z.view.undesired {
		earlier(since.Add(z.r.timing.AdoptedRecheckInterval))
	}

	for _, at := range z.view.deploying {
		earlier(at.Add(z.r.poll))
	}

	if z.ca != nil {
		for _, l := range z.ownLeaves() {
			if !z.stale(l) && z.ca.Certificate.NotAfter.After(l.cert.NotAfter) {
				earlier(l.cert.NotAfter.Add(-z.r.leaves.RenewBefore))
			}
		}
	}

	return max(next.Sub(z.now), minRequeue)
}
