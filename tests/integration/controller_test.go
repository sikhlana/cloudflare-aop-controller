package integration_test

import (
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves/leavestest"
)

const (
	zoneName = "example.com"
	api      = "api.example.com"
	www      = "www.example.com"
	poll     = 20 * time.Millisecond
)

// scenario is one test's cluster, stub and zone, with eu-1's namespace and CAs for eu-1 and us-1, and an opted-in
// Gateway eu-1 serves. Every test shares the API server and envtest deletes nothing a test leaves, so each test's
// controllers follow Gateway classes named after its namespace, and see no other test's Gateways.
type scenario struct {
	c       cluster
	stub    *stub
	zone    string
	eu      string
	euCA    leavestest.CA
	usCA    leavestest.CA
	gateway types.NamespacedName
}

func newScenario(t *testing.T, activation time.Duration) *scenario {
	t.Helper()

	c := startCluster(t)
	isolate(t, c)

	sc := &scenario{
		c:    c,
		stub: newStub(t, activation),
		eu:   newNamespace(t, c),
		euCA: leavestest.NewCA(t, "eu-1 a", time.Now().Add(year)),
		usCA: leavestest.NewCA(t, "us-1 a", time.Now().Add(year)),
	}
	sc.zone = sc.stub.addZone(zoneName)
	sc.gateway = createGateway(t, c, "eu", sc.class("eu"))

	return sc
}

// class names the test's Gateway class for a cluster.
func (sc *scenario) class(cluster string) string {
	return sc.c.namespace + "-" + cluster
}

// eu1 is eu-1's config, for the test's Gateways of its class.
func (sc *scenario) eu1() controllerConfig {
	return controllerConfig{cluster: "eu-1", namespace: sc.eu, gatewayClasses: []string{sc.class("eu")}}
}

// ownedBy returns the certificate a hostname links to when it's a leaf cluster owns, or "".
func (sc *scenario) ownedBy(t *testing.T, hostname, cluster string) string {
	t.Helper()

	id := sc.stub.linked(sc.zone)[hostname]

	if id != "" && slices.Contains(sc.stub.owned(sc.zone, cluster), id) {
		return id
	}

	return ""
}

// waitLinked waits for every hostname to link to one of cluster's leaves and be active.
func (sc *scenario) waitLinked(t *testing.T, cluster string, hostnames ...string) {
	t.Helper()

	require.Eventually(t, func() bool {
		return !slices.ContainsFunc(hostnames, func(h string) bool {
			return sc.ownedBy(t, h, cluster) == "" || sc.stub.status(sc.zone, h) != cloudflare.StatusActive
		})
	}, eventually, poll, "%v never linked to %s's leaves: %v", hostnames, cluster, sc.stub.linked(sc.zone))
}

// waitUnlinked waits for a hostname to have no link.
func (sc *scenario) waitUnlinked(t *testing.T, hostname string) {
	t.Helper()

	require.Eventually(t, func() bool {
		_, ok := sc.stub.linked(sc.zone)[hostname]

		return !ok
	}, eventually, poll, "%s was never voided", hostname)
}

// waitEvent waits for an Event with reason on the object of kind and name, and returns it.
func (sc *scenario) waitEvent(t *testing.T, kind, name, reason string) string {
	t.Helper()

	var note string

	require.Eventually(t, func() bool {
		found := events(t, sc.c, kind, name, reason)

		if len(found) > 0 {
			note = found[0].Note
		}

		return len(found) > 0
	}, eventually, poll, "no %s Event on %s %s", reason, kind, name)

	return note
}

// sawRoute waits for the controller's cache to hold the scenario's route serving hostnames.
func (sc *scenario) sawRoute(t *testing.T, ctrl *controllerUnderTest, hostnames ...string) {
	t.Helper()

	var route gatewayv1.HTTPRoute

	ctrl.sees(t, types.NamespacedName{Namespace: sc.c.namespace, Name: routeName}, &route, func() bool {
		var got []string

		for _, h := range route.Spec.Hostnames {
			got = append(got, string(h))
		}

		return slices.Equal(got, hostnames)
	})
}

// TestLinkFromScratch links two hostnames to one new leaf, reports the route ready once both are active, serves the
// per-zone metrics, and leaves no leaf's private key in any Secret or ConfigMap.
func TestLinkFromScratch(t *testing.T) {
	sc := newScenario(t, 300*time.Millisecond)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA, sc.usCA)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api, www)

	r := startReplica(t, writeConfig(t, sc.eu1()), withStub(sc.stub))
	r.release()

	sc.waitLinked(t, "eu-1", api, www)
	assert.Len(t, sc.stub.owned(sc.zone, "eu-1"), 1, "one leaf for both")
	assert.Equal(t, sc.ownedBy(t, api, "eu-1"), sc.ownedBy(t, www, "eu-1"))
	assert.Contains(t, sc.waitEvent(t, "HTTPRoute", routeName, "HostnamesReady"), "linked and active")

	t.Run("no leaf key in the cluster", func(t *testing.T) {
		keys := sc.stub.privateKeys()
		require.NotEmpty(t, keys)

		var secrets corev1.SecretList
		require.NoError(t, sc.c.client.List(t.Context(), &secrets))

		var configMaps corev1.ConfigMapList
		require.NoError(t, sc.c.client.List(t.Context(), &configMaps))

		for _, key := range keys {
			body := pemBody(key)

			for _, s := range secrets.Items {
				for k, v := range s.Data {
					assert.NotContains(t, string(v), body, "Secret %s/%s key %s", s.Namespace, s.Name, k)
				}
			}

			for _, cm := range configMaps.Items {
				for k, v := range cm.Data {
					assert.NotContains(t, v, body, "ConfigMap %s/%s key %s", cm.Namespace, cm.Name, k)
				}
			}
		}
	})

	t.Run("metrics", func(t *testing.T) {
		var body string

		require.Eventually(t, func() bool {
			body = scrapeMetrics(t, r)

			return regexp.MustCompile(`(?m)^cloudflare_aop_hostnames_linked\{[^}]*zone="example.com"[^}]*\} 2$`).
				MatchString(body)
		}, eventually, poll, "the linked gauge never read 2")

		for _, family := range []string{
			"cloudflare_aop_hostnames_desired",
			"cloudflare_aop_hostnames_pending",
			"cloudflare_aop_leaves",
			"cloudflare_aop_leaves_earliest_expiry_timestamp_seconds",
			"cloudflare_aop_leaves_previous_ca",
			"cloudflare_aop_sibling_certificates_expired",
			"cloudflare_aop_api_calls_total",
			"cloudflare_aop_reconcile_duration_seconds",
			"workqueue_adds_total",
			"controller_runtime_reconcile_total",
		} {
			assert.Contains(t, body, "# TYPE "+family+" ", "family %s", family)
		}

		assert.NotContains(t, body, api, "no series carries a hostname")
	})
}

// TestRouteReplacedKeepsItsLink deletes the only route serving a hostname and recreates it within the adopted re-check
// interval: no link write is made for it, even once the interval has passed.
func TestRouteReplacedKeepsItsLink(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api)

	eu1 := startController(t, sc.stub, sc.eu1())
	sc.waitLinked(t, "eu-1", api)
	writes := len(sc.stub.writes("eu-1"))

	deleteRoute(t, sc.c)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api)
	sc.sawRoute(t, eu1, api)

	eu1.clock.advance(2 * eu1.config.recheckOrDefault())
	eu1.reconcileAfter(t, sc.c, sc.gateway)

	assert.Len(t, sc.stub.writes("eu-1"), writes, "no link write for a route recreated within the interval")
	assert.NotEmpty(t, sc.ownedBy(t, api, "eu-1"))
}

// TestSiblingsShareAHostname runs eu-1 and us-1 against one zone: us-1 adopts eu-1's link while it still deploys;
// once eu-1 stops serving the hostname it voids its link, and us-1 claims it at its next re-check.
func TestSiblingsShareAHostname(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA, sc.usCA)

	us := newNamespace(t, sc.c)
	createPKI(t, sc.c, us, sc.usCA, sc.euCA, sc.usCA)
	usGateway := createGateway(t, sc.c, "us", sc.class("us"))
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway, usGateway}, api)

	eu1 := startController(t, sc.stub, sc.eu1())

	require.Eventually(t, func() bool { return sc.ownedBy(t, api, "eu-1") != "" }, eventually, poll)
	sc.stub.setStatus(sc.zone, api, cloudflare.StatusPendingDeployment)

	us1 := startController(t, sc.stub, controllerConfig{
		cluster: "us-1", namespace: us, gatewayClasses: []string{sc.class("us")},
	})

	require.Eventually(t, func() bool {
		return slices.ContainsFunc(sc.stub.requests(), func(c stubCall) bool {
			return c.who == "us-1" && c.hostname == api && c.linkStatus == cloudflare.StatusPendingDeployment
		})
	}, eventually, poll, "us-1 never read the deploying link")
	us1.reconcileAfter(t, sc.c, usGateway)

	assert.Empty(t, sc.stub.writes("us-1"), "us-1 adopted the deploying link")
	assert.NotEmpty(t, sc.ownedBy(t, api, "eu-1"))

	sc.stub.setStatus(sc.zone, api, cloudflare.StatusActive)
	optOut(t, sc.c, sc.gateway)

	var gw gatewayv1.Gateway
	eu1.sees(t, sc.gateway, &gw, func() bool { return gw.Annotations[discovery.Annotation] == "" })
	eu1.reconcileAfter(t, sc.c, usGateway)
	eu1.clock.advance(eu1.config.recheckOrDefault())
	eu1.reconcileAfter(t, sc.c, usGateway)

	sc.waitUnlinked(t, api)
	assert.Empty(t, recordedHostnames(t, sc.c, sc.eu), "eu-1 forgot the voided hostname")
	assert.Empty(t, sc.stub.writes("us-1"), "us-1 waits for its re-check")

	us1.clock.advance(us1.config.recheckOrDefault())
	us1.reconcileAfter(t, sc.c, usGateway)

	sc.waitLinked(t, "us-1", api)
	assert.Equal(t, []string{api}, recordedHostnames(t, sc.c, us))
	require.Eventually(t, func() bool { return len(sc.stub.owned(sc.zone, "eu-1")) == 0 }, eventually, poll,
		"eu-1's emptied leaf was never deleted")
}

// TestCAChangeCompletes switches eu-1's CA Secret to another CA the bundle holds: the leaf the old CA signed is
// rotated out, and the metric of leaves the current CA didn't sign goes from 1 to 0.
func TestCAChangeCompletes(t *testing.T) {
	sc := newScenario(t, time.Second)
	next := leavestest.NewCA(t, "eu-1 b", time.Now().Add(year))
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA, next)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api, www)

	eu1 := startController(t, sc.stub, sc.eu1())
	sc.waitLinked(t, "eu-1", api, www)

	previousCA := func() int64 {
		v, _ := eu1.gauge(t, "cloudflare_aop.leaves.previous_ca")

		return v
	}

	setCA(t, sc.c, sc.eu, next)

	require.Eventually(t, func() bool { return previousCA() == 1 }, eventually, poll, "the old leaf was never counted")
	require.Eventually(t, func() bool {
		owned := sc.stub.owned(sc.zone, "eu-1")

		return len(owned) == 1 && signedBy(t, sc.stub.certificates(sc.zone)[owned[0]], next) && previousCA() == 0
	}, eventually, poll, "the CA change never completed")

	sc.waitLinked(t, "eu-1", api, www)
}

// TestRestartMidRotation stops eu-1 after it uploaded a rotation's new leaf and repointed one of two hostnames: the next
// leader reuses the new leaf, repoints the other, and deletes the old leaf.
func TestRestartMidRotation(t *testing.T) {
	sc := newScenario(t, 0)
	next := leavestest.NewCA(t, "eu-1 b", time.Now().Add(year))
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA, next)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api, www)

	first := startController(t, sc.stub, sc.eu1())
	sc.waitLinked(t, "eu-1", api, www)

	old := sc.ownedBy(t, api, "eu-1")
	sc.stub.failAfter(http.MethodPut, "/origin_tls_client_auth/hostnames", http.StatusInternalServerError, 1, -1)
	setCA(t, sc.c, sc.eu, next)

	require.Eventually(t, func() bool {
		id := sc.ownedBy(t, api, "eu-1")

		return id != "" && id != old && sc.ownedBy(t, www, "eu-1") == old
	}, eventually, poll, "the rotation never stopped part-way")
	require.Equal(t, 2, sc.stub.uploads("eu-1"))

	require.NoError(t, first.stop(t))
	sc.stub.clearFailures()

	startController(t, sc.stub, sc.eu1())

	require.Eventually(t, func() bool {
		owned := sc.stub.owned(sc.zone, "eu-1")

		return len(owned) == 1 && owned[0] != old && sc.ownedBy(t, www, "eu-1") == owned[0]
	}, eventually, poll, "the rotation never resumed")
	assert.Equal(t, 2, sc.stub.uploads("eu-1"), "the new leaf was reused")
}

// TestFailoverVoidsFromTheRecord stops the leader after a hostname stops being desired and before its void is due: the
// standby that takes the lease voids it from the record.
func TestFailoverVoidsFromTheRecord(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api, www)

	file := writeConfig(t, sc.eu1())
	leader := startController(t, sc.stub, sc.eu1())
	sc.waitLinked(t, "eu-1", api, www)

	standby := &controllerUnderTest{config: sc.eu1(), clock: &testClock{}, reader: sdkmetric.NewManualReader()}
	standby.replica = startReplica(t, file, withStub(sc.stub), withClock(standby.clock), withReader(standby.reader))
	standby.release()

	setHostnames(t, sc.c, api)
	sc.sawRoute(t, leader, api)
	require.NoError(t, leader.stop(t))

	require.Eventually(t, standby.elected, eventually, poll, "the standby never took the lease")
	require.Eventually(t, func() bool { return standby.reconciles(t) > 0 }, eventually, poll)

	standby.clock.advance(standby.config.recheckOrDefault())
	standby.reconcileAfter(t, sc.c, sc.gateway)

	sc.waitUnlinked(t, www)
	assert.NotEmpty(t, sc.ownedBy(t, api, "eu-1"))
	assert.Equal(t, []string{api}, recordedHostnames(t, sc.c, sc.eu))
	assert.Equal(t, 1, sc.stub.uploads("eu-1"), "the new leader reuses the leaf the old one uploaded")
}

// TestRouteRemovedWhileStopped removes a hostname while no replica runs: the next leader voids it from the record.
func TestRouteRemovedWhileStopped(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api, www)

	first := startController(t, sc.stub, sc.eu1())
	sc.waitLinked(t, "eu-1", api, www)
	require.NoError(t, first.stop(t))

	setHostnames(t, sc.c, api)

	next := startController(t, sc.stub, sc.eu1())
	require.Eventually(t, func() bool { return next.reconciles(t) > 0 }, eventually, poll)

	next.clock.advance(next.config.recheckOrDefault())
	next.reconcileAfter(t, sc.c, sc.gateway)

	sc.waitUnlinked(t, www)
	assert.Equal(t, []string{api}, recordedHostnames(t, sc.c, sc.eu))
}

// TestMissingBundleMakesNoWrites starts eu-1 before its trust bundle exists: it writes nothing and reports the bundle,
// then links once the bundle appears.
func TestMissingBundleMakesNoWrites(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api)

	startController(t, sc.stub, sc.eu1())

	sc.waitEvent(t, "Gateway", sc.gateway.Name, "TrustBundleUnreadable")
	assert.Empty(t, sc.stub.writes("eu-1"))

	createBundle(t, sc.c, sc.eu, sc.euCA)
	sc.waitLinked(t, "eu-1", api)
}

// TestFullZoneReported needs a leaf in a zone holding ten sibling certificates: it uploads and deletes nothing, counts
// the hostname pending and reports the full zone on the Gateway.
func TestFullZoneReported(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA, sc.usCA)

	for range 10 {
		sc.stub.addCertificate(sc.zone, sc.usCA.Leaf(t, "us-1", time.Now().Add(25*24*time.Hour)))
	}

	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api)

	eu1 := startController(t, sc.stub, sc.eu1())

	assert.Contains(t, sc.waitEvent(t, "Gateway", sc.gateway.Name, "ZoneFull"), zoneName)
	require.Eventually(t, func() bool {
		v, ok := eu1.gauge(t, "cloudflare_aop.hostnames.pending")

		return ok && v == 1
	}, eventually, poll)
	assert.Empty(t, sc.stub.writes("eu-1"))
}

// TestExpiredSiblingCertificateReported finds an expired sibling certificate in the zone: it's reported on the Gateway
// with the zone and its expiry, counted, and still there after a resync.
func TestExpiredSiblingCertificateReported(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA, sc.usCA)

	expiry := time.Now().Add(-time.Hour).Truncate(time.Second)
	expired := sc.stub.addCertificate(sc.zone, sc.usCA.Leaf(t, "us-1", expiry))
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api)

	eu1 := startController(t, sc.stub, sc.eu1())

	note := sc.waitEvent(t, "Gateway", sc.gateway.Name, "SiblingCertificateExpired")
	assert.Contains(t, note, zoneName)
	assert.Contains(t, note, expiry.UTC().Format(time.RFC3339))
	sc.waitLinked(t, "eu-1", api)

	eu1.clock.advance(2 * eu1.config.resyncOrDefault())
	eu1.reconcileAfter(t, sc.c, sc.gateway)

	assert.Contains(t, sc.stub.certificates(sc.zone), expired, "never deleted")

	v, ok := eu1.gauge(t, "cloudflare_aop.sibling_certificates.expired")
	assert.True(t, ok)
	assert.Equal(t, int64(1), v)
}

// TestLinkVoidedByHandRelinked voids a hostname outside the cluster: the next resync links it again.
func TestLinkVoidedByHandRelinked(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api)

	eu1 := startController(t, sc.stub, sc.eu1())
	sc.waitLinked(t, "eu-1", api)

	sc.stub.void(sc.zone, api)
	eu1.clock.advance(eu1.config.resyncOrDefault())
	eu1.reconcileAfter(t, sc.c, sc.gateway)

	sc.waitLinked(t, "eu-1", api)
}

// TestFailingCallsRemoveNothing fails every Cloudflare call across resyncs while a hostname is due a void: every link
// and leaf stays, and the void happens once calls succeed again.
func TestFailingCallsRemoveNothing(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api, www)

	eu1 := startController(t, sc.stub, sc.eu1())
	sc.waitLinked(t, "eu-1", api, www)

	linked, certs := sc.stub.linked(sc.zone), sc.stub.certificates(sc.zone)

	sc.stub.fail("", "", http.StatusInternalServerError, -1)
	setHostnames(t, sc.c, api)
	sc.sawRoute(t, eu1, api)

	for range 3 {
		eu1.clock.advance(eu1.config.resyncOrDefault())
		eu1.reconcileAfter(t, sc.c, sc.gateway)
	}

	assert.Equal(t, linked, sc.stub.linked(sc.zone), "every link stays")
	assert.Equal(t, certs, sc.stub.certificates(sc.zone), "every leaf stays")

	sc.stub.clearFailures()
	sc.waitUnlinked(t, www)
}

// signedBy reports whether ca signed the certificate in certPEM.
func signedBy(t *testing.T, certPEM string, ca leavestest.CA) bool {
	t.Helper()

	cert, err := leaves.ParseCertificate(certPEM)
	require.NoError(t, err)

	return cert.CheckSignatureFrom(ca.Certificate) == nil
}

// pemBody returns a stretch of a PEM block's base64 body from past the header every RSA key shares, as it would appear
// in a copy of the key.
func pemBody(p string) string {
	var lines []string

	for line := range strings.Lines(p) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "-----") {
			lines = append(lines, line)
		}
	}

	return strings.Join(lines, "")[100:164]
}

// scrapeMetrics reads the replica's metrics server, once it listens.
func scrapeMetrics(t *testing.T, r *replica) string {
	t.Helper()

	addr := r.metrics.Addr()

	if addr == nil {
		return ""
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr.String()+"/metrics", nil)
	require.NoError(t, err)

	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	defer res.Body.Close()

	b, err := io.ReadAll(res.Body)
	require.NoError(t, err)

	return string(b)
}
