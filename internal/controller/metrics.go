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
	desired        otelmetric.Int64Gauge
	linked         otelmetric.Int64Gauge
	pending        otelmetric.Int64Gauge
	leaves         otelmetric.Int64Gauge
	previousCA     otelmetric.Int64Gauge
	siblingExpired otelmetric.Int64Gauge
	earliestExpiry otelmetric.Float64Gauge
	recheckCycle   otelmetric.Float64Gauge
	duration       otelmetric.Float64Histogram
	calls          otelmetric.Int64Counter
}

func newInstruments(mp otelmetric.MeterProvider) (*instruments, error) {
	m := mp.Meter(meterName)

	var (
		i    instruments
		errs [10]error
	)

	i.calls, errs[9] = newCallCounter(mp)

	i.desired, errs[0] = m.Int64Gauge("cloudflare_aop.hostnames.desired",
		otelmetric.WithDescription("Exact hostnames the opted-in Gateways serve in the zone."))
	i.linked, errs[1] = m.Int64Gauge("cloudflare_aop.hostnames.linked",
		otelmetric.WithDescription("Desired hostnames linked, owned or adopted, to an active leaf the bundle trusts."))
	i.pending, errs[2] = m.Int64Gauge("cloudflare_aop.hostnames.pending",
		otelmetric.WithDescription("Desired hostnames not linked yet."))
	i.leaves, errs[3] = m.Int64Gauge("cloudflare_aop.leaves",
		otelmetric.WithDescription("This cluster's own leaves uploaded to the zone."))
	i.previousCA, errs[4] = m.Int64Gauge("cloudflare_aop.leaves.previous_ca",
		otelmetric.WithDescription("Own leaves the current CA didn't sign."))
	i.siblingExpired, errs[5] = m.Int64Gauge(
		"cloudflare_aop.sibling_certificates.expired",
		otelmetric.WithDescription(
			"Certificates in the zone that verify against the bundle, aren't own and have expired.",
		),
	)
	i.earliestExpiry, errs[6] = m.Float64Gauge("cloudflare_aop.leaves.earliest_expiry_timestamp",
		otelmetric.WithDescription("When the first of the zone's own leaves expires, as a Unix timestamp."),
		otelmetric.WithUnit("s"))
	i.recheckCycle, errs[7] = m.Float64Gauge("cloudflare_aop.adopted_recheck.cycle",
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
	zone := otelmetric.WithAttributes(attribute.String("zone", z.zone.Name))

	var linked, own, previous, expired int64

	for h := range z.desired {
		if z.linkedActive(h) {
			linked++
		}
	}

	var earliest time.Time

	for _, l := range z.view.certs {
		switch {
		case l.cert == nil:
		case z.owned(l):
			own++

			if earliest.IsZero() || l.cert.NotAfter.Before(earliest) {
				earliest = l.cert.NotAfter
			}

			if pki.CAErr == nil && l.cert.CheckSignatureFrom(pki.CA.Certificate) != nil {
				previous++
			}
		case z.policy.Trusted(l.cert) && !z.now.Before(l.cert.NotAfter):
			expired++
		}
	}

	m := r.metrics
	m.desired.Record(ctx, int64(len(z.desired)), zone)
	m.linked.Record(ctx, linked, zone)
	m.pending.Record(ctx, int64(len(z.desired))-linked, zone)
	m.leaves.Record(ctx, own, zone)
	m.siblingExpired.Record(ctx, expired, zone)

	if pki.CAErr == nil {
		m.previousCA.Record(ctx, previous, zone)
	}

	if !earliest.IsZero() {
		m.earliestExpiry.Record(ctx, float64(earliest.Unix()), zone)
	}

	if z.cycle > 0 {
		m.recheckCycle.Record(ctx, z.cycle.Seconds(), zone)
	}

	m.duration.Record(ctx, took.Seconds(), otelmetric.WithAttributes(
		attribute.String("zone", z.zone.Name),
		attribute.String("outcome", outcome(err)),
	))
}

func outcome(err error) string {
	if err != nil {
		return outcomeError
	}

	return outcomeSuccess
}

// callError is a Cloudflare call that failed, so a failed reconcile can tell Cloudflare's failures from the record's.
type callError struct {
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
		return &callError{err: err}
	}

	return nil
}
