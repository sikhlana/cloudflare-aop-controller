package controller

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	otelmetric "go.opentelemetry.io/otel/metric"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
)

// meterName names the controller's instrumentation scope.
const meterName = "go.saifmahmud.name/cloudflare-aop-controller/internal/controller"

// The outcomes a call or a reconcile is counted under.
const (
	outcomeSuccess = "success"
	outcomeError   = "error"
)

// The operations Cloudflare calls are counted under.
const (
	opListZones        = "list_zones"
	opListCertificates = "list_certificates"
	opUpload           = "upload"
	opDelete           = "delete"
	opReadHostname     = "read_hostname"
	opWriteHostname    = "write_hostname"
)

// instruments are the controller's own metrics, each labelled only by zone and, where it has them, operation and
// outcome. docs/observability.md lists them as Prometheus renders them.
type instruments struct {
	duration otelmetric.Float64Histogram
	calls    otelmetric.Int64Counter

	// The gauges are observed from each zone's last measure, so a zone dropped from the zone list, or with nothing to
	// measure, has no series rather than a stale one.
	meter          otelmetric.Meter
	desired        otelmetric.Int64ObservableGauge
	linked         otelmetric.Int64ObservableGauge
	pending        otelmetric.Int64ObservableGauge
	leaves         otelmetric.Int64ObservableGauge
	previousCA     otelmetric.Int64ObservableGauge
	siblingExpired otelmetric.Int64ObservableGauge
	earliestExpiry otelmetric.Float64ObservableGauge
	recheckCycle   otelmetric.Float64ObservableGauge
}

func newInstruments(mp otelmetric.MeterProvider) (*instruments, error) {
	m := mp.Meter(meterName)

	var (
		i    instruments
		errs [10]error
	)

	i.calls, errs[9] = newCallCounter(mp)

	i.desired, errs[0] = m.Int64ObservableGauge("cloudflare_aop.hostnames.desired",
		otelmetric.WithDescription("Exact hostnames the opted-in Gateways serve in the zone."))
	i.linked, errs[1] = m.Int64ObservableGauge("cloudflare_aop.hostnames.linked",
		otelmetric.WithDescription("Desired hostnames linked, owned or adopted, to an active leaf the bundle trusts."))
	i.pending, errs[2] = m.Int64ObservableGauge("cloudflare_aop.hostnames.pending",
		otelmetric.WithDescription("Desired hostnames not linked yet."))
	i.leaves, errs[3] = m.Int64ObservableGauge("cloudflare_aop.leaves",
		otelmetric.WithDescription("This cluster's own leaves uploaded to the zone."))
	i.previousCA, errs[4] = m.Int64ObservableGauge("cloudflare_aop.leaves.previous_ca",
		otelmetric.WithDescription("Own leaves the current CA didn't sign."))
	i.siblingExpired, errs[5] = m.Int64ObservableGauge(
		"cloudflare_aop.sibling_certificates.expired",
		otelmetric.WithDescription(
			"Certificates in the zone that verify against the bundle, aren't own and have expired.",
		),
	)
	i.meter = m
	i.earliestExpiry, errs[6] = m.Float64ObservableGauge("cloudflare_aop.leaves.earliest_expiry_timestamp",
		otelmetric.WithDescription("When the first of the zone's own leaves expires, as a Unix timestamp."),
		otelmetric.WithUnit("s"))
	i.recheckCycle, errs[7] = m.Float64ObservableGauge("cloudflare_aop.adopted_recheck.cycle",
		otelmetric.WithDescription("How long the last pass over the zone's adopted links took."),
		otelmetric.WithUnit("s"))
	i.duration, errs[8] = m.Float64Histogram("cloudflare_aop.reconcile.duration",
		otelmetric.WithDescription("How long each zone reconcile took."), otelmetric.WithUnit("s"))

	if err := errors.Join(errs[:]...); err != nil {
		return nil, err
	}

	return &i, nil
}

// newCallCounter returns the counter of Cloudflare calls. The SDK returns one instrument for one name, so the zone
// list's lister and the reconciler count into the same series.
func newCallCounter(mp otelmetric.MeterProvider) (otelmetric.Int64Counter, error) {
	return mp.Meter(meterName).Int64Counter("cloudflare_aop.api.calls",
		otelmetric.WithDescription("Cloudflare API calls by operation and outcome."))
}

// recordMetrics records the zone's metrics from what the run knows, even when it failed part-way.
func (r *Reconciler) recordMetrics(ctx context.Context, z *zoneRun, pki PKI, err error, took time.Duration) {
	var linked int64

	for h := range z.desired {
		if z.linkedActive(h) {
			linked++
		}
	}

	own, previous, expired, earliest := z.countLeaves(pki)

	r.mu.Lock()

	series := r.series[z.zone.Name]

	if series == nil || series.zoneID != z.zone.ID {
		series = &zoneSeries{zoneID: z.zone.ID}
		r.series[z.zone.Name] = series
	}

	series.desired, series.linked = int64(len(z.desired)), linked
	series.leaves, series.siblingExpired = own, expired

	if pki.CAErr == nil {
		series.previousCA = &previous
	}

	series.earliestExpiry = nil

	if !earliest.IsZero() {
		v := float64(earliest.Unix())
		series.earliestExpiry = &v
	}

	switch {
	case len(z.view.adopted) == 0:
		series.cycle = nil
	case z.cycle > 0:
		v := z.cycle.Seconds()
		series.cycle = &v
	}

	r.mu.Unlock()

	r.metrics.duration.Record(ctx, took.Seconds(), otelmetric.WithAttributes(
		attribute.String("zone", z.zone.Name),
		attribute.String("outcome", outcome(err)),
	))
}

// countLeaves counts the zone's own leaves, those the current CA didn't sign and the expired sibling certificates, and
// finds the earliest expiry among own leaves not being deleted. An own leaf listed as deleted, a status that never
// changes, counts in neither own count, so a CA change can bring the previous-CA count to 0; it still takes a slot.
func (z *zoneRun) countLeaves(
	pki PKI,
) (own, previous, expired int64, earliest time.Time) { //nolint:nonamedreturns // Four counts read best named.
	for _, l := range z.view.certs {
		switch {
		case l.cert == nil:
		case z.owned(l) && l.Status == cloudflare.StatusDeleted:
		case z.owned(l):
			own++

			if !dying(l) && (earliest.IsZero() || l.cert.NotAfter.Before(earliest)) {
				earliest = l.cert.NotAfter
			}

			if pki.CAErr == nil && l.cert.CheckSignatureFrom(pki.CA.Certificate) != nil {
				previous++
			}
		case z.policy.Trusted(l.cert) && !z.now.Before(l.cert.NotAfter):
			expired++
		}
	}

	return own, previous, expired, earliest
}

// zoneSeries is a zone's last measures for the observed gauges, with the ID of the zone they were taken in. A nil
// measure has no series: the CA wasn't readable yet, no own leaf is left, or nothing is adopted.
type zoneSeries struct {
	zoneID                                  string
	desired, linked, leaves, siblingExpired int64
	previousCA                              *int64
	earliestExpiry, cycle                   *float64
}

// observe reports each zone's last measures.
func (r *Reconciler) observe(_ context.Context, o otelmetric.Observer) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	m := r.metrics

	for zone, s := range r.series {
		attrs := otelmetric.WithAttributes(attribute.String("zone", zone))

		o.ObserveInt64(m.desired, s.desired, attrs)
		o.ObserveInt64(m.linked, s.linked, attrs)
		o.ObserveInt64(m.pending, s.desired-s.linked, attrs)
		o.ObserveInt64(m.leaves, s.leaves, attrs)
		o.ObserveInt64(m.siblingExpired, s.siblingExpired, attrs)

		if s.previousCA != nil {
			o.ObserveInt64(m.previousCA, *s.previousCA, attrs)
		}

		if s.earliestExpiry != nil {
			o.ObserveFloat64(m.earliestExpiry, *s.earliestExpiry, attrs)
		}

		if s.cycle != nil {
			o.ObserveFloat64(m.recheckCycle, *s.cycle, attrs)
		}
	}

	return nil
}

func outcome(err error) string {
	if err != nil {
		return outcomeError
	}

	return outcomeSuccess
}

// callError is a Cloudflare call that failed, so a failed reconcile can tell Cloudflare's failures from the record's.
type callError struct {
	op  string
	err error
}

func (e *callError) Error() string {
	return e.err.Error()
}

func (e *callError) Unwrap() error {
	return e.err
}

// metered counts each call it passes on by operation and outcome, labelled with its zone when it has one, and marks
// each failure as a callError.
type metered struct {
	next  Cloudflare
	calls otelmetric.Int64Counter
	zone  string
}

func (m *metered) ListZones(ctx context.Context) ([]cloudflare.Zone, error) {
	zones, err := m.next.ListZones(ctx)

	return zones, m.count(ctx, opListZones, err)
}

func (m *metered) ListCertificates(ctx context.Context, zoneID string) ([]cloudflare.Certificate, error) {
	certs, err := m.next.ListCertificates(ctx, zoneID)

	return certs, m.count(ctx, opListCertificates, err)
}

func (m *metered) Upload(ctx context.Context, zoneID, certificatePEM, privateKeyPEM string) (cloudflare.Certificate,
	error,
) {
	cert, err := m.next.Upload(ctx, zoneID, certificatePEM, privateKeyPEM)

	return cert, m.count(ctx, opUpload, err)
}

func (m *metered) Delete(ctx context.Context, zoneID, certificateID string) error {
	return m.count(ctx, opDelete, m.next.Delete(ctx, zoneID, certificateID))
}

func (m *metered) ReadHostname(ctx context.Context, zoneID, hostname string) (cloudflare.Link, error) {
	link, err := m.next.ReadHostname(ctx, zoneID, hostname)

	return link, m.count(ctx, opReadHostname, err)
}

func (m *metered) WriteHostname(ctx context.Context, zoneID string, w cloudflare.Write) error {
	return m.count(ctx, opWriteHostname, m.next.WriteHostname(ctx, zoneID, w))
}

func (m *metered) count(ctx context.Context, op string, err error) error {
	attrs := []attribute.KeyValue{attribute.String("operation", op), attribute.String("outcome", outcome(err))}

	if m.zone != "" {
		attrs = append(attrs, attribute.String("zone", m.zone))
	}

	m.calls.Add(ctx, 1, otelmetric.WithAttributes(attrs...))

	if err != nil {
		return &callError{op: op, err: err}
	}

	return nil
}
