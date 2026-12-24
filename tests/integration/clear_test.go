package integration_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/links"
)

const (
	orgZoneName = "example.org"
	oldOrg      = "old.example.org"
)

// addOwnLeaf uploads an eu-1 leaf signed by ca to the zone and links hostnames to it, enabled and active, as this
// cluster left them, and returns its ID.
func (sc *scenario) addOwnLeaf(t *testing.T, zoneID string, hostnames ...string) string {
	t.Helper()

	id := sc.stub.addCertificate(zoneID, sc.euCA.Leaf(t, "eu-1", time.Now().Add(20*24*time.Hour)))

	for _, h := range hostnames {
		sc.stub.link(zoneID, h, id)
	}

	return id
}

// writeRecord creates the record ConfigMap in namespace, holding data: one key per zone, its hostnames one per line.
func writeRecord(t *testing.T, c cluster, namespace string, data map[string]string) {
	t.Helper()

	require.NoError(t, c.client.Create(t.Context(), &corev1.ConfigMap{
		Name: links.DefaultRecordName, Namespace: namespace, Data: data,
	}))
}

// recordData reads the record ConfigMap's data in namespace, or nil when it doesn't exist.
func recordData(t *testing.T, c cluster, namespace string) map[string]string {
	t.Helper()

	var cm corev1.ConfigMap

	err := c.client.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: links.DefaultRecordName}, &cm)

	if client.IgnoreNotFound(err) == nil && err != nil {
		return nil
	}

	require.NoError(t, err)

	return cm.Data
}

// callsIn returns the requests the stub answered in the zone.
func (s *stub) callsIn(zoneID string) []stubCall {
	var out []stubCall

	for _, c := range s.requests() {
		if strings.HasPrefix(c.path, "zones/"+zoneID+"/") {
			out = append(out, c)
		}
	}

	return out
}

// logged reports whether a JSON log line has the message and, when zone isn't empty, names the zone.
func logged(logs *testLog, msg, zone string) bool {
	for line := range strings.Lines(logs.String()) {
		var record map[string]any

		if json.Unmarshal([]byte(line), &record) != nil {
			continue
		}

		if record["msg"] == msg && (zone == "" || record["zone"] == zone) {
			return true
		}
	}

	return false
}

// TestLeaderClearsAListedZone restarts eu-1 with example.org listed for clearing: the leader voids its link there at
// once, with no wait for the adopted re-check interval, forgets it, deletes its leaf and logs the zone cleared, then
// makes no further call in example.org while it leads.
func TestLeaderClearsAListedZone(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api)
	sc.addOwnLeaf(t, org, oldOrg)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: oldOrg + "\n"})

	cfg := sc.eu1()
	cfg.clearZones = []string{orgZoneName}
	eu1 := startController(t, sc.stub, cfg)

	require.Eventually(t, func() bool { return logged(eu1.logs, "cleared zone", orgZoneName) }, eventually, poll,
		"the zone was never logged cleared")

	assert.Empty(t, sc.stub.linked(org), "the own link is voided")
	assert.Empty(t, sc.stub.owned(org, "eu-1"), "the own leaf is deleted")
	assert.NotContains(t, recordData(t, sc.c, sc.eu), orgZoneName, "its hostname is forgotten")

	var voids int

	for _, c := range sc.stub.callsIn(org) {
		if c.method == http.MethodPut && c.hostname == oldOrg && strings.HasSuffix(c.path, " void") {
			voids++
		}
	}

	assert.Equal(t, 1, voids, "voided with enabled null")

	sc.waitLinked(t, "eu-1", api)

	calls := len(sc.stub.callsIn(org))

	eu1.clock.advance(eu1.config.resyncOrDefault())
	eu1.reconcileAfter(t, sc.c, sc.gateway)
	eu1.reconcileAfter(t, sc.c, sc.gateway)

	assert.Len(t, sc.stub.callsIn(org), calls, "no further call in the cleared zone")
}

// TestLeaderClearsAListedZoneWithoutAnAllowlist lists example.org for clearing with no allowlist: the hostname a route
// serves there is never linked, no leaf is uploaded there, and the route gets an Event saying why.
func TestLeaderClearsAListedZoneWithoutAnAllowlist(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, "new.example.org", api)

	cfg := sc.eu1()
	cfg.clearZones = []string{orgZoneName}
	eu1 := startController(t, sc.stub, cfg)

	sc.waitLinked(t, "eu-1", api)
	require.Eventually(t, func() bool { return logged(eu1.logs, "cleared zone", orgZoneName) }, eventually, poll)

	assert.Contains(t, notes(events(t, sc.c, "HTTPRoute", routeName, "HostnameSkipped")),
		"hostname new.example.org can't be linked: its zone example.org is listed for clearing")

	for _, c := range sc.stub.callsIn(org) {
		assert.Equal(t, http.MethodGet, c.method, "no write in example.org: %+v", c)
	}

	assert.Empty(t, sc.stub.certificates(org))
}

// TestLeaderClearsWithoutACASecret clears a listed zone while the CA Secret doesn't exist: clearing mints nothing.
func TestLeaderClearsWithoutACASecret(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createBundle(t, sc.c, sc.eu, sc.euCA)
	sc.addOwnLeaf(t, org, oldOrg)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: oldOrg + "\n"})

	cfg := sc.eu1()
	cfg.clearZones = []string{orgZoneName}
	eu1 := startController(t, sc.stub, cfg)

	require.Eventually(t, func() bool { return logged(eu1.logs, "cleared zone", orgZoneName) }, eventually, poll)
	assert.Empty(t, sc.stub.linked(org))
	assert.Empty(t, sc.stub.owned(org, "eu-1"))
}

// TestLeaderClearsNothingWithoutABundle makes no write in a listed zone while the trust bundle is missing, since
// ownership is decided against it, and clears it at a resync once the bundle appears.
func TestLeaderClearsNothingWithoutABundle(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api)
	own := sc.addOwnLeaf(t, org, oldOrg)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: oldOrg + "\n"})

	cfg := sc.eu1()
	cfg.clearZones = []string{orgZoneName}
	cfg.resync, cfg.recheck = 2*time.Second, time.Second
	eu1 := startController(t, sc.stub, cfg)

	sc.waitEvent(t, "Gateway", sc.gateway.Name, "TrustBundleUnreadable")
	assert.Empty(t, sc.stub.writes("eu-1"))
	assert.Equal(t, map[string]string{oldOrg: own}, sc.stub.linked(org))

	createBundle(t, sc.c, sc.eu, sc.euCA)
	require.Eventually(t, func() bool { return logged(eu1.logs, "cleared zone", orgZoneName) }, eventually, poll)
	assert.Empty(t, sc.stub.linked(org))
}

// TestLeafListedAsDeletedEndsClearing clears a zone whose only own leaf Cloudflare lists as deleted, a status it never
// moves on from: nothing is left, so the zone is cleared without a delete.
func TestLeafListedAsDeletedEndsClearing(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	own := sc.addOwnLeaf(t, org)
	sc.stub.setCertificateStatus(org, own, cloudflare.StatusDeleted)

	cfg := sc.eu1()
	cfg.clearZones = []string{orgZoneName}
	eu1 := startController(t, sc.stub, cfg)

	require.Eventually(t, func() bool { return logged(eu1.logs, "cleared zone", orgZoneName) }, eventually, poll)

	for _, c := range sc.stub.callsIn(org) {
		assert.NotEqual(t, http.MethodDelete, c.method, "the deleted leaf isn't deleted again")
	}
}
