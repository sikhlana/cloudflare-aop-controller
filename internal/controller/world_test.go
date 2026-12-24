package controller_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/controller"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves/leavestest"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/zones"
)

const (
	day         = 24 * time.Hour
	zoneID      = "zone-1"
	zoneName    = "example.com"
	clusterName = "eu-1"
	lifetime    = 30 * day
	renewBefore = 10 * day
	resync      = 10 * time.Minute
	recheck     = time.Minute
	poll        = 30 * time.Second
)

var (
	start    = time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	zone     = cloudflare.Zone{ID: zoneID, Name: zoneName}
	gateway  = types.NamespacedName{Namespace: "edge", Name: "public"}
	webRoute = discovery.RouteRef{Kind: discovery.KindHTTPRoute, Namespace: "shop", Name: "web"}
	errBoom  = errors.New("boom")
)

// call is one call the reconciler made to Cloudflare or the record.
type call struct {
	op       string
	hostname string
	cert     string
}

// event is one Event the reconciler recorded.
type event struct {
	regarding string
	eventtype string
	reason    string
	note      string
}

// world is one zone as Cloudflare holds it, the record and the cluster, behind the generated mocks: the reconciler
// under test sees it only through its consumer interfaces.
type world struct {
	t *testing.T

	now     time.Time
	ca      leavestest.CA
	oldCA   leavestest.CA
	sibling leavestest.CA
	bundle  []leavestest.CA

	bundleErr error
	caErr     error

	// listed, when set, is the zone list the zone-list runnable completes once before the reconciler starts; listedMu
	// guards it, set with setListed, while a zone-list runnable runs beside the test.
	listed   []cloudflare.Zone
	listedMu sync.Mutex
	skipped  []discovery.Skipped
	desired  map[string]bool

	// gatewayOf, when it names a hostname, is the Gateway serving it in place of the public one.
	gatewayOf map[string]types.NamespacedName

	// slowDeletes keeps a deleted certificate listed as pending deletion, as Cloudflare does while it removes one.
	slowDeletes bool
	allowlist   []string
	clearZones  []string

	certs  []cloudflare.Certificate
	links  map[string]cloudflare.Link
	record map[string]map[string]bool
	loads  int
	nextID int

	// fail, when set, returns the error a call fails with, or nil to let it through.
	fail func(c call) error

	calls  []call
	events []event
	logs   bytes.Buffer

	// periodic holds the Cloudflare calls made on the periodic lane, as cloudflare.Periodic marks them.
	periodic []call
	reader   *sdkmetric.ManualReader
	rec      *controller.Reconciler
	zones    *zones.Zones
}

// newWorld returns an empty zone for cluster eu-1, whose CA Secret holds CA "eu-1 b", with "eu-1 a" (its previous CA)
// and us-1's CA in the bundle.
func newWorld(t *testing.T) *world {
	t.Helper()

	w := &world{
		t:       t,
		now:     start,
		ca:      leavestest.NewCA(t, "eu-1 b", start.Add(365*day)),
		oldCA:   leavestest.NewCA(t, "eu-1 a", start.Add(365*day)),
		sibling: leavestest.NewCA(t, "us-1", start.Add(365*day)),
		desired: map[string]bool{},
		links:   map[string]cloudflare.Link{},
		record:  map[string]map[string]bool{},
		reader:  sdkmetric.NewManualReader(),
	}
	w.bundle = []leavestest.CA{w.oldCA, w.ca, w.sibling}

	return w
}

// start builds the reconciler, as a replica that just became leader does.
func (w *world) start() *world {
	w.t.Helper()

	ctrl := gomock.NewController(w.t)

	cf := NewMockCloudflare(ctrl)
	cf.EXPECT().ListCertificates(gomock.Any(), zoneID).DoAndReturn(w.listCertificates).AnyTimes()
	cf.EXPECT().ReadHostname(gomock.Any(), zoneID, gomock.Any()).DoAndReturn(w.readHostname).AnyTimes()
	cf.EXPECT().WriteHostname(gomock.Any(), zoneID, gomock.Any()).DoAndReturn(w.writeHostname).AnyTimes()
	cf.EXPECT().Upload(gomock.Any(), zoneID, gomock.Any(), gomock.Any()).DoAndReturn(w.upload).AnyTimes()
	cf.EXPECT().Delete(gomock.Any(), zoneID, gomock.Any()).DoAndReturn(w.delete).AnyTimes()

	state := NewMockClusterState(ctrl)
	state.EXPECT().Desired(gomock.Any()).DoAndReturn(w.desiredResult).AnyTimes()
	state.EXPECT().PKI(gomock.Any()).DoAndReturn(w.pki).AnyTimes()
	state.EXPECT().Reference(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
		func(_ context.Context, kind string, key types.NamespacedName) *corev1.ObjectReference {
			return &corev1.ObjectReference{Kind: kind, Namespace: key.Namespace, Name: key.Name}
		}).AnyTimes()

	record := NewMockRecord(ctrl)
	record.EXPECT().Load(gomock.Any()).DoAndReturn(w.loadRecord).AnyTimes()
	record.EXPECT().Hostnames(gomock.Any()).DoAndReturn(w.recordHostnames).AnyTimes()
	record.EXPECT().Add(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(w.recordAdd).AnyTimes()
	record.EXPECT().Remove(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(w.recordRemove).AnyTimes()

	events := NewMockEvents(ctrl)
	events.EXPECT().Eventf(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(),
		gomock.Any()).Do(w.event).AnyTimes()

	logger := slog.New(slog.NewJSONHandler(&w.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	z := zones.New(zones.Params{
		Lister: cf,
		Config: cloudflare.Config{Zones: w.allowlist, ClearZones: w.clearZones},
		Logger: logger,
	})

	w.zones = z

	if w.listed != nil {
		cf.EXPECT().ListZones(gomock.Any()).DoAndReturn(func(context.Context) ([]cloudflare.Zone, error) {
			w.listedMu.Lock()
			defer w.listedMu.Unlock()

			return w.listed, nil
		}).AnyTimes()
		w.listOnce(z)
	}

	rec, err := controller.New(controller.Params{
		Cloudflare:  cf,
		State:       state,
		Record:      record,
		Events:      events,
		Zones:       z,
		ClusterName: clusterName,
		Leaves:      leaves.Config{Lifetime: lifetime, RenewBefore: renewBefore},
		Timing:      controller.TimingConfig{ResyncInterval: resync, AdoptedRecheckInterval: recheck},
		Settings: controller.Settings{
			Now:            func() time.Time { return w.now },
			ActivationPoll: poll,
		},
		MeterProvider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(w.reader)),
		Logger:        logger,
	})
	require.NoError(w.t, err)

	w.rec = rec

	return w
}

// listOnce runs the zone-list runnable until its first complete listing is marked, then stops it.
func (w *world) listOnce(z *zones.Zones) {
	w.t.Helper()

	ctx, cancel := context.WithCancel(w.t.Context())
	done := make(chan error, 1)

	go func() { done <- z.Runnable(time.Hour).Start(ctx) }()

	for e := range z.Events() {
		if e.Object == (cloudflare.Zone{}) {
			break
		}
	}

	cancel()
	require.NoError(w.t, <-done)
}

// setListed sets the zone list the zone-list runnable gets from its next listing.
func (w *world) setListed(listed ...cloudflare.Zone) {
	w.listedMu.Lock()
	defer w.listedMu.Unlock()

	w.listed = listed
}

// reconcile reconciles the zone, requiring it to succeed.
func (w *world) reconcile() reconcile.Result {
	w.t.Helper()

	res, err := w.rec.Reconcile(w.t.Context(), zone)
	require.NoError(w.t, err)

	return res
}

// reconcileErr reconciles the zone and returns its error.
func (w *world) reconcileErr() error {
	w.t.Helper()

	_, err := w.rec.Reconcile(w.t.Context(), zone)

	return err
}

// advance moves the clock on by d.
func (w *world) advance(d time.Duration) {
	w.now = w.now.Add(d)
}

// desire makes hostnames desired, each served by the web route through the public Gateway.
func (w *world) desire(hostnames ...string) {
	for _, h := range hostnames {
		w.desired[h] = true
	}
}

// undesire makes hostnames no longer desired.
func (w *world) undesire(hostnames ...string) {
	for _, h := range hostnames {
		delete(w.desired, h)
	}
}

// addLeaf uploads a leaf ca signs for cluster, expiring at notAfter, and links hostnames to it, enabled and active.
func (w *world) addLeaf(ca leavestest.CA, cluster string, notAfter time.Time, hostnames ...string) string {
	w.t.Helper()

	id := w.newID()
	w.certs = append(w.certs, cloudflare.Certificate{
		ID:        id,
		PEM:       ca.Leaf(w.t, cluster, notAfter),
		Status:    cloudflare.StatusActive,
		ExpiresOn: notAfter,
	})

	for _, h := range hostnames {
		w.links[h] = w.linkTo(h, id, cloudflare.StatusActive)
	}

	return id
}

// addOwnLeaf adds an eu-1 leaf ca signs, linking hostnames to it and recording them, as this cluster left them.
func (w *world) addOwnLeaf(ca leavestest.CA, notAfter time.Time, hostnames ...string) string {
	w.t.Helper()

	id := w.addLeaf(ca, clusterName, notAfter, hostnames...)

	for _, h := range hostnames {
		w.recordOne(zoneName, h)
	}

	return id
}

// activate makes every link active, as Cloudflare does once it has deployed them.
func (w *world) activate() {
	for h, l := range w.links {
		l.Status = cloudflare.StatusActive
		w.links[h] = l
	}
}

// setStatus sets a hostname's link status.
func (w *world) setStatus(hostname string, s cloudflare.Status) {
	l := w.links[hostname]
	l.Status = s
	w.links[hostname] = l
}

// ownLeaves returns the IDs of eu-1's certificates in the zone.
func (w *world) ownLeaves() []string {
	w.t.Helper()

	var out []string

	for _, c := range w.certs {
		cert, err := leaves.ParseCertificate(c.PEM)
		require.NoError(w.t, err)

		if cert.Subject.CommonName == clusterName {
			out = append(out, c.ID)
		}
	}

	return out
}

// linksTo returns the hostnames enabled and linked to the certificate.
func (w *world) linksTo(id string) []string {
	var out []string

	for h, l := range w.links {
		if l.Linked && l.Enabled == cloudflare.EnabledTrue && l.CertificateID == id {
			out = append(out, h)
		}
	}

	slices.Sort(out)

	return out
}

// ops returns the calls with the operation, in order.
func (w *world) ops(op string) []call {
	var out []call

	for _, c := range w.calls {
		if c.op == op {
			out = append(out, c)
		}
	}

	return out
}

// index returns the position of the first call matching c, or -1.
func (w *world) index(c call) int {
	return slices.Index(w.calls, c)
}

// changes returns the calls that change Cloudflare or the record.
func (w *world) changes() []call {
	var out []call

	for _, c := range w.calls {
		switch c.op {
		case "write", "void", "upload", "delete", "add", "remove":
			out = append(out, c)
		}
	}

	return out
}

// forget clears the calls and Events seen so far.
func (w *world) forget() {
	w.calls, w.events, w.periodic = nil, nil, nil
	w.logs.Reset()
}

// eventsWith returns the Events with the reason.
func (w *world) eventsWith(reason string) []event {
	var out []event

	for _, e := range w.events {
		if e.reason == reason {
			out = append(out, e)
		}
	}

	return out
}

// logLines returns the JSON log lines at or above level.
func (w *world) logLines(level slog.Level) []map[string]any {
	w.t.Helper()

	var out []map[string]any

	sc := bufio.NewScanner(bytes.NewReader(w.logs.Bytes()))

	for sc.Scan() {
		var line map[string]any
		require.NoError(w.t, json.Unmarshal(sc.Bytes(), &line))

		var l slog.Level
		require.NoError(w.t, l.UnmarshalText([]byte(line["level"].(string))))

		if l >= level {
			out = append(out, line)
		}
	}

	return out
}

// metrics collects every data point the reconciler recorded, by instrument name.
func (w *world) metrics() map[string][]metricdata.Aggregation {
	w.t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(w.t, w.reader.Collect(w.t.Context(), &rm))

	out := map[string][]metricdata.Aggregation{}

	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			out[m.Name] = append(out[m.Name], m.Data)
		}
	}

	return out
}

// hasSeries reports whether an instrument has a data point for the zone.
func (w *world) hasSeries(name string) bool {
	w.t.Helper()

	for _, data := range w.metrics()[name] {
		for _, set := range attributeSets(data) {
			if v, ok := set.Value("zone"); ok && v.AsString() == zoneName {
				return true
			}
		}
	}

	return false
}

// floatGauge returns the float gauge's value for the zone, and whether it has one.
func (w *world) floatGauge(name string) (float64, bool) {
	w.t.Helper()

	for _, data := range w.metrics()[name] {
		g, isGauge := data.(metricdata.Gauge[float64])
		require.True(w.t, isGauge, "%s is a float gauge", name)

		for _, dp := range g.DataPoints {
			if v, ok := dp.Attributes.Value("zone"); ok && v.AsString() == zoneName {
				return dp.Value, true
			}
		}
	}

	return 0, false
}

// gauge returns the int gauge's value for the zone, failing if it has none.
func (w *world) gauge(name string) int64 {
	w.t.Helper()

	for _, data := range w.metrics()[name] {
		g, isGauge := data.(metricdata.Gauge[int64])
		require.True(w.t, isGauge, "%s is an int gauge", name)

		for _, dp := range g.DataPoints {
			if v, ok := dp.Attributes.Value("zone"); ok && v.AsString() == zoneName {
				return dp.Value
			}
		}
	}

	require.FailNow(w.t, "no value for "+name)

	return 0
}

func (w *world) newID() string {
	w.nextID++

	return fmt.Sprintf("cert-%02d", w.nextID)
}

func (w *world) linkTo(hostname, id string, s cloudflare.Status) cloudflare.Link {
	i := slices.IndexFunc(w.certs, func(c cloudflare.Certificate) bool { return c.ID == id })
	require.GreaterOrEqual(w.t, i, 0, "no certificate %s", id)

	return cloudflare.Link{
		Hostname:       hostname,
		Linked:         true,
		CertificateID:  id,
		CertificatePEM: w.certs[i].PEM,
		Enabled:        cloudflare.EnabledTrue,
		Status:         s,
		ExpiresOn:      w.certs[i].ExpiresOn,
	}
}

func (w *world) recordOne(zone, hostname string) {
	if w.record[zone] == nil {
		w.record[zone] = map[string]bool{}
	}

	w.record[zone][hostname] = true
}

// do records c and returns the error the test scripted for it.
func (w *world) do(c call) error {
	w.calls = append(w.calls, c)

	if w.fail != nil {
		if err := w.fail(c); err != nil {
			w.calls[len(w.calls)-1].op += " failed"

			return err
		}
	}

	return nil
}

// doCloudflare records a Cloudflare call c made with ctx, and the lane it took, and returns the error the test scripted
// for it.
func (w *world) doCloudflare(ctx context.Context, c call) error {
	if cloudflare.IsPeriodic(ctx) {
		w.periodic = append(w.periodic, c)
	}

	return w.do(c)
}

func (w *world) listCertificates(ctx context.Context, _ string) ([]cloudflare.Certificate, error) {
	if err := w.doCloudflare(ctx, call{op: "list"}); err != nil {
		return nil, err
	}

	return slices.Clone(w.certs), nil
}

func (w *world) readHostname(ctx context.Context, _, hostname string) (cloudflare.Link, error) {
	if err := w.doCloudflare(ctx, call{op: "read", hostname: hostname}); err != nil {
		return cloudflare.Link{}, err
	}

	if l, ok := w.links[hostname]; ok {
		return l, nil
	}

	return cloudflare.Link{Hostname: hostname}, nil
}

func (w *world) writeHostname(ctx context.Context, _ string, wr cloudflare.Write) error {
	op := "write"

	if wr.Void {
		op = "void"
	}

	if err := w.doCloudflare(ctx, call{op: op, hostname: wr.Hostname, cert: wr.CertificateID}); err != nil {
		return err
	}

	if wr.Void {
		delete(w.links, wr.Hostname)

		return nil
	}

	w.links[wr.Hostname] = w.linkTo(wr.Hostname, wr.CertificateID, cloudflare.StatusPendingDeployment)

	return nil
}

func (w *world) upload(ctx context.Context, _, certificatePEM, privateKeyPEM string) (cloudflare.Certificate, error) {
	id := w.newID()

	if err := w.doCloudflare(ctx, call{op: "upload", cert: id}); err != nil {
		return cloudflare.Certificate{}, err
	}

	require.Less(w.t, len(w.certs), 10, "uploaded into a full zone")
	require.NotEmpty(w.t, privateKeyPEM)

	cert, err := leaves.ParseCertificate(certificatePEM)
	require.NoError(w.t, err)

	c := cloudflare.Certificate{
		ID:        id,
		PEM:       certificatePEM,
		Status:    cloudflare.StatusPendingDeployment,
		ExpiresOn: cert.NotAfter,
	}
	w.certs = append(w.certs, c)

	return c, nil
}

func (w *world) delete(ctx context.Context, _, id string) error {
	if err := w.doCloudflare(ctx, call{op: "delete", cert: id}); err != nil {
		return err
	}

	require.Empty(w.t, w.linksTo(id), "deleted a certificate hostnames still link to")

	if w.slowDeletes {
		for i := range w.certs {
			if w.certs[i].ID == id {
				w.certs[i].Status = cloudflare.StatusPendingDeletion
			}
		}

		return nil
	}

	w.certs = slices.DeleteFunc(w.certs, func(c cloudflare.Certificate) bool { return c.ID == id })

	return nil
}

func (w *world) desiredResult(context.Context) (discovery.Result, error) {
	res := discovery.Result{Zones: map[string]discovery.Zone{}, Skipped: w.skipped}

	var hostnames []discovery.Hostname

	for _, h := range slices.Sorted(maps.Keys(w.desired)) {
		gw, ok := w.gatewayOf[h]

		if !ok {
			gw = gateway
		}

		hostnames = append(hostnames, discovery.Hostname{
			Name:     h,
			Routes:   []discovery.RouteRef{webRoute},
			Gateways: []types.NamespacedName{gw},
		})
	}

	if len(hostnames) > 0 {
		res.Zones[zoneName] = discovery.Zone{Zone: zone, Hostnames: hostnames}
	}

	return res, nil
}

func (w *world) pki(context.Context) controller.PKI {
	if w.caErr != nil {
		return controller.PKI{CAErr: w.caErr, Bundle: leavestest.Bundle(w.t, w.bundle...)}
	}

	if w.bundleErr != nil {
		return controller.PKI{CA: w.ca.Parse(w.t), BundleErr: w.bundleErr}
	}

	return controller.PKI{CA: w.ca.Parse(w.t), Bundle: leavestest.Bundle(w.t, w.bundle...)}
}

func (w *world) loadRecord(context.Context) (map[string][]string, error) {
	w.loads++

	out := map[string][]string{}

	for z, hs := range w.record {
		out[z] = slices.Sorted(maps.Keys(hs))
	}

	return out, nil
}

func (w *world) recordHostnames(zone string) []string {
	return slices.Sorted(maps.Keys(w.record[zone]))
}

func (w *world) recordAdd(_ context.Context, zone string, hostnames ...string) error {
	for _, h := range hostnames {
		if err := w.do(call{op: "add", hostname: h}); err != nil {
			return err
		}

		w.recordOne(zone, h)
	}

	return nil
}

func (w *world) recordRemove(_ context.Context, zone string, hostnames ...string) error {
	for _, h := range hostnames {
		if err := w.do(call{op: "remove", hostname: h}); err != nil {
			return err
		}

		delete(w.record[zone], h)
	}

	return nil
}

func (w *world) event(regarding, _ runtime.Object, eventtype, reason, _, note string, args ...any) {
	ref, ok := regarding.(*corev1.ObjectReference)
	require.True(w.t, ok, "Events refer to objects by reference")

	w.events = append(w.events, event{
		regarding: ref.Kind + "/" + ref.Namespace + "/" + ref.Name,
		eventtype: eventtype,
		reason:    reason,
		note:      fmt.Sprintf(note, args...),
	})
}

// hostnames returns n hostnames in the zone, sorted.
func hostnames(prefix string, n int) []string {
	out := make([]string, n)

	for i := range out {
		out[i] = fmt.Sprintf("%s%03d.%s", prefix, i, zoneName)
	}

	return out
}
