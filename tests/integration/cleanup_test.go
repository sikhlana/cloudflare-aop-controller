package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.uber.org/fx"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.saifmahmud.name/pkg/cli"
	"go.saifmahmud.name/pkg/http/httphealth"
	"go.saifmahmud.name/pkg/http/httpserver"
	"go.saifmahmud.name/pkg/kernel"
	"go.saifmahmud.name/pkg/kernelrun"
	"go.saifmahmud.name/pkg/log"
	"go.saifmahmud.name/pkg/telemetry/metric"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/app"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/cleanup"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/config/configtest"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/controller"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/metrics"
)

// fastCleanup shortens the cleanup command's poll and no-progress limit, so a run that can't finish ends in seconds.
var fastCleanup = cleanup.Settings{Poll: 100 * time.Millisecond, Limit: time.Second}

// deploymentName names the controller's Deployment in the tests that stop it.
const deploymentName = "cloudflare-aop-controller"

// cleanupRun is one run of the cleanup command's graph, as the hook Job runs it.
type cleanupRun struct {
	logs     *testLog
	cancel   context.CancelCauseFunc
	finished chan struct{}
	err      error
}

// cleanupConfig is eu-1's config for the cleanup command, calling Cloudflare as "cleanup" so its calls stand apart
// from a running controller's.
func (sc *scenario) cleanupConfig() controllerConfig {
	cfg := sc.eu1()
	cfg.tokenName = "cleanup"

	return cfg
}

// startCleanup runs the cleanup command's graph for cfg against s, with the lease and the passes shortened. Cancelling
// with a cause stops it as a signal would.
func startCleanup(t *testing.T, s *stub, cfg controllerConfig) *cleanupRun {
	t.Helper()

	ctx, cancel := context.WithCancelCause(t.Context())
	r := &cleanupRun{logs: &testLog{}, cancel: cancel, finished: make(chan struct{})}

	graph := []fx.Option{
		fx.Supply(slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))),
		app.Config(writeConfig(t, cfg)),
		kube.WithSettings(fastLease),
		cloudflare.WithSettings(cloudflare.Settings{BaseURL: s.baseURL()}),
		cleanup.WithSettings(fastCleanup),
		cleanup.ProvideRunner(),
		metric.WithMeterProvider(sdkmetric.NewMeterProvider()),
		app.InfrastructureModules(),
		app.DomainModules(),
		app.ServiceModules(),
	}

	go func() {
		defer close(r.finished)

		r.err = kernelrun.Run(ctx, kernelrun.Options{}, graph...)
	}()

	t.Cleanup(func() {
		cancel(nil)
		<-r.finished

		if t.Failed() {
			t.Logf("cleanup logs:\n%s", r.logs.String())
		}
	})

	return r
}

// wait returns what the run returned once it has, failing the test if it doesn't end in time.
func (r *cleanupRun) wait(t *testing.T) error {
	t.Helper()

	select {
	case <-r.finished:
		return r.err
	case <-time.After(eventually):
		require.FailNow(t, "the cleanup run didn't return in time")

		return nil
	}
}

// done reports whether the run has returned.
func (r *cleanupRun) done() bool {
	select {
	case <-r.finished:
		return true
	default:
		return false
	}
}

// runCleanup runs the cleanup command to its end and returns the run.
func runCleanup(t *testing.T, s *stub, cfg controllerConfig) *cleanupRun {
	t.Helper()

	r := startCleanup(t, s, cfg)
	r.wait(t)

	return r
}

// warnings returns the run's Warn lines giving up on something left, as their attributes.
func (r *cleanupRun) warnings(t *testing.T) []map[string]string {
	t.Helper()

	var out []map[string]string

	for line := range strings.Lines(r.logs.String()) {
		var record map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &record))

		if record["level"] != "WARN" || record["msg"] != "giving up on something left" {
			continue
		}

		attrs := map[string]string{}

		for _, k := range []string{"zone", "hostname", "certificate_id", "reason"} {
			if v, ok := record[k].(string); ok {
				attrs[k] = v
			}
		}

		out = append(out, attrs)
	}

	return out
}

// createDeployment creates the controller's Deployment in namespace with replicas; nothing runs its pods in envtest.
func createDeployment(t *testing.T, c cluster, namespace string, replicas int32) {
	t.Helper()

	labels := map[string]string{"app.kubernetes.io/name": "cloudflare-aop-controller"}

	require.NoError(t, c.client.Create(t.Context(), &appsv1.Deployment{
		Namespace: namespace, Name: deploymentName,
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "controller", Image: "controller"}}},
			},
		},
	}))
}

// replicas reads the controller's Deployment's replicas.
func replicas(t *testing.T, c cluster, namespace string) int32 {
	t.Helper()

	var d appsv1.Deployment
	require.NoError(t, c.client.Get(t.Context(), types.NamespacedName{Namespace: namespace, Name: deploymentName}, &d))

	return *d.Spec.Replicas
}

// leaseIn reads the controller's Lease in namespace.
func leaseIn(t *testing.T, c cluster, namespace string) *coordinationv1.Lease {
	t.Helper()

	var l coordinationv1.Lease
	require.NoError(t, c.client.Get(t.Context(), client.ObjectKey{
		Namespace: namespace,
		Name:      kube.DefaultLeaderElectionID,
	}, &l))

	return &l
}

// requestsBy returns the requests who sent.
func (s *stub) requestsBy(who string) []stubCall {
	var out []stubCall

	for _, c := range s.requests() {
		if c.who == who {
			out = append(out, c)
		}
	}

	return out
}

// cleanupVoids returns the hostnames the cleanup command voided, in order.
func (s *stub) cleanupVoids() []string {
	var out []string

	for _, c := range s.writes("cleanup") {
		if c.method == http.MethodPut && strings.HasSuffix(c.path, " void") {
			out = append(out, c.hostname)
		}
	}

	return out
}

// hostnamesIn returns n hostnames in example.org.
func hostnamesIn(n int) []string {
	out := make([]string, n)

	for i := range out {
		out[i] = fmt.Sprintf("h%02d.example.org", i)
	}

	return out
}

// recordOf formats hostnames as the record holds them.
func recordOf(hostnames ...string) string {
	return strings.Join(hostnames, "\n") + "\n"
}

// TestCleanupClearsEverything voids the recorded links, deletes the own leaves, deletes the emptied record and exits
// zero.
func TestCleanupClearsEverything(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	own := sc.addOwnLeaf(t, org, oldOrg)
	sibling := sc.stub.addCertificate(org, sc.usCA.Leaf(t, "us-1", time.Now().Add(20*24*time.Hour)))
	sc.stub.link(org, "api.example.org", sibling)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf("api.example.org", oldOrg)})

	r := runCleanup(t, sc.stub, sc.cleanupConfig())

	require.NoError(t, r.err)
	assert.Equal(t, []string{oldOrg}, sc.stub.cleanupVoids(), "only the own link is voided")
	assert.Equal(t, map[string]string{"api.example.org": sibling}, sc.stub.linked(org), "the sibling's stays")
	assert.Empty(t, sc.stub.owned(org, "eu-1"))
	assert.NotContains(t, sc.stub.certificates(org), own)
	assert.Nil(t, recordData(t, sc.c, sc.eu), "the emptied record is deleted")
	assert.True(t, logged(r.logs, "cleared zone", orgZoneName))
}

// TestCleanupWithoutABundle finds the bundle missing before it stops anything: the Deployment keeps its replicas,
// nothing is written and the run fails naming the bundle.
func TestCleanupWithoutABundle(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA)
	sc.addOwnLeaf(t, org, oldOrg)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(oldOrg)})
	createDeployment(t, sc.c, sc.eu, 2)
	t.Setenv(configtest.EnvPrefix+"CLEANUP_DEPLOYMENT", deploymentName)

	r := runCleanup(t, sc.stub, sc.cleanupConfig())

	require.ErrorContains(t, r.err, "trust bundle")
	assert.Equal(t, int32(2), replicas(t, sc.c, sc.eu), "the controller keeps running")
	assert.Empty(t, sc.stub.requests(), "no Cloudflare call")
	assert.Equal(t, map[string]string{orgZoneName: recordOf(oldOrg)}, recordData(t, sc.c, sc.eu))
}

// TestCleanupWithoutACASecret clears with no CA Secret: it mints nothing, so it needs none.
func TestCleanupWithoutACASecret(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createBundle(t, sc.c, sc.eu, sc.euCA)
	sc.addOwnLeaf(t, org, oldOrg)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(oldOrg)})

	require.NoError(t, runCleanup(t, sc.stub, sc.cleanupConfig()).err)
	assert.Empty(t, sc.stub.linked(org))
	assert.Empty(t, sc.stub.owned(org, "eu-1"))
}

// TestCleanupCoversEveryZoneItMayHaveTouched clears a managed zone the record doesn't name and a recorded zone off the
// allowlist, and makes no call in a zone the token lists that it never managed.
func TestCleanupCoversEveryZoneItMayHaveTouched(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	net := sc.stub.addZone("example.net")
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	unrecorded := sc.addOwnLeaf(t, sc.zone)
	sc.addOwnLeaf(t, org, oldOrg)
	untouched := sc.addOwnLeaf(t, net)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(oldOrg)})

	cfg := sc.cleanupConfig()
	cfg.zones = []string{zoneName}

	require.NoError(t, runCleanup(t, sc.stub, cfg).err)
	assert.NotContains(t, sc.stub.certificates(sc.zone), unrecorded, "a managed zone's leaf without record entries")
	assert.Empty(t, sc.stub.linked(org), "the recorded zone off the allowlist is cleared")
	assert.Empty(t, sc.stub.owned(org, "eu-1"))
	assert.Empty(t, sc.stub.callsIn(net), "no call in a zone never managed")
	assert.Contains(t, sc.stub.certificates(net), untouched)
}

// TestCleanupRecordedZoneTheTokenNoLongerLists keeps a recorded zone the token doesn't list in the record and fails
// naming it, logging it as left.
func TestCleanupRecordedZoneTheTokenNoLongerLists(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(oldOrg)})

	r := runCleanup(t, sc.stub, sc.cleanupConfig())

	require.ErrorIs(t, r.err, cleanup.ErrLeft)
	require.ErrorContains(t, r.err, "zone example.org (zone not listed by the token)")
	assert.Equal(t, map[string]string{orgZoneName: recordOf(oldOrg)}, recordData(t, sc.c, sc.eu))
	assert.Equal(t, []map[string]string{{"zone": orgZoneName, "reason": "zone not listed by the token"}},
		r.warnings(t))
}

// TestCleanupListedZoneTheTokenDoesntList skips a zone listed for clearing that the token doesn't list and the record
// doesn't name, logging it, and doesn't count it as left.
func TestCleanupListedZoneTheTokenDoesntList(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)

	cfg := sc.cleanupConfig()
	cfg.clearZones = []string{orgZoneName}

	r := runCleanup(t, sc.stub, cfg)

	require.NoError(t, r.err)
	assert.True(t, logged(r.logs, "skipped a zone listed for clearing that the token doesn't list", orgZoneName))
}

// TestCleanupWaitsForTheLeadingController starts cleanup while a controller replica leads, with no Deployment named:
// cleanup writes nothing until the replica releases the lease, then clears.
func TestCleanupWaitsForTheLeadingController(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	sc.addOwnLeaf(t, org, oldOrg)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(oldOrg)})

	leaderCfg := sc.eu1()
	leaderCfg.tokenName = "controller"
	leader := startController(t, sc.stub, leaderCfg)

	r := startCleanup(t, sc.stub, sc.cleanupConfig())

	require.Eventually(t, func() bool {
		return logged(r.logs, "waiting for the controller's lease; the controller must stop first", "")
	}, eventually, poll)

	// Several lease durations, in which a cleanup ignoring the lease would have cleared the zone.
	time.Sleep(3 * fastLease.LeaseDuration)
	assert.Empty(t, sc.stub.requestsBy("cleanup"), "no call while the controller leads")
	assert.False(t, r.done())

	require.NoError(t, leader.stop(t))
	require.NoError(t, r.wait(t))
	assert.Equal(t, []string{oldOrg}, sc.stub.cleanupVoids())
}

// TestCleanupLosesTheLease has another holder take the lease part-way through a pass: cleanup stops writing and fails.
func TestCleanupLosesTheLease(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)

	hostnames := hostnamesIn(20)
	sc.addOwnLeaf(t, org, hostnames...)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(hostnames...)})

	cfg := sc.cleanupConfig()
	cfg.rate = 5

	r := startCleanup(t, sc.stub, cfg)

	require.Eventually(t, func() bool { return len(sc.stub.cleanupVoids()) > 0 }, eventually, poll)

	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		l := leaseIn(t, sc.c, sc.eu)
		now := metav1.NowMicro()
		l.Spec.HolderIdentity = new("intruder")
		l.Spec.AcquireTime, l.Spec.RenewTime = &now, &now
		l.Spec.LeaseDurationSeconds = new(int32(3600))

		return sc.c.client.Update(t.Context(), l)
	}))

	require.ErrorIs(t, r.wait(t), cleanup.ErrLeaseLost)

	writes := len(sc.stub.writes("cleanup"))

	time.Sleep(5 * fastLease.RetryPeriod)

	assert.Len(t, sc.stub.writes("cleanup"), writes, "no write after the run ended")
	assert.Less(t, len(sc.stub.cleanupVoids()), len(hostnames), "stopped part-way")
	assert.Equal(t, "intruder", *leaseIn(t, sc.c, sc.eu).Spec.HolderIdentity, "the lease isn't taken back")
}

// TestCleanupStopsTheDeploymentFirst scales the named Deployment to 0 before any Cloudflare call.
func TestCleanupStopsTheDeploymentFirst(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	sc.addOwnLeaf(t, org, oldOrg)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(oldOrg)})
	createDeployment(t, sc.c, sc.eu, 2)
	t.Setenv(configtest.EnvPrefix+"CLEANUP_DEPLOYMENT", deploymentName)

	var (
		once  sync.Once
		first int32 = -1
	)

	sc.stub.beforeEach(func(stubCall) {
		once.Do(func() {
			var d appsv1.Deployment

			key := types.NamespacedName{Namespace: sc.eu, Name: deploymentName}

			if sc.c.client.Get(t.Context(), key, &d) == nil {
				first = *d.Spec.Replicas
			}
		})
	})

	require.NoError(t, runCleanup(t, sc.stub, sc.cleanupConfig()).err)
	assert.Equal(t, int32(0), first, "the Deployment has 0 replicas at the first Cloudflare call")
	assert.Empty(t, sc.stub.owned(org, "eu-1"))
}

// TestCleanupWithTheDeploymentGone goes on to take the lease and clear when the named Deployment doesn't exist.
func TestCleanupWithTheDeploymentGone(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	sc.addOwnLeaf(t, org, oldOrg)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(oldOrg)})
	t.Setenv(configtest.EnvPrefix+"CLEANUP_DEPLOYMENT", deploymentName)

	require.NoError(t, runCleanup(t, sc.stub, sc.cleanupConfig()).err)
	assert.Empty(t, sc.stub.owned(org, "eu-1"))
}

// TestCleanupWithLeaderElectionOff waits the stop wait after scaling the Deployment to 0 before any Cloudflare call.
func TestCleanupWithLeaderElectionOff(t *testing.T) {
	const stopWait = 2 * time.Second

	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	sc.addOwnLeaf(t, org, oldOrg)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(oldOrg)})
	createDeployment(t, sc.c, sc.eu, 1)
	t.Setenv(configtest.EnvPrefix+"CLEANUP_DEPLOYMENT", deploymentName)
	t.Setenv(configtest.EnvPrefix+"CLEANUP_STOP_WAIT", stopWait.String())

	var (
		once  sync.Once
		first time.Time
	)

	sc.stub.beforeEach(func(stubCall) { once.Do(func() { first = time.Now() }) })

	cfg := sc.cleanupConfig()
	cfg.electionOff = true
	started := time.Now()

	require.NoError(t, runCleanup(t, sc.stub, cfg).err)
	assert.Equal(t, int32(0), replicas(t, sc.c, sc.eu))
	assert.GreaterOrEqual(t, first.Sub(started), stopWait, "no Cloudflare call within the stop wait")
}

// TestCleanupRetriesARefusedDelete has Cloudflare refuse the first delete, as it may just after the voids: a later pass
// deletes the leaf and the run exits zero.
func TestCleanupRetriesARefusedDelete(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	sc.addOwnLeaf(t, org, oldOrg)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(oldOrg)})
	sc.stub.fail(http.MethodDelete, "/certificates/", http.StatusBadRequest, 1)

	require.NoError(t, runCleanup(t, sc.stub, sc.cleanupConfig()).err)
	assert.Empty(t, sc.stub.owned(org, "eu-1"))
}

// TestCleanupDoesntRereadSettledHostnames refuses the first delete, so a second pass runs: it doesn't read again a
// hostname a route serves that the first pass read pointing at no own leaf.
func TestCleanupDoesntRereadSettledHostnames(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	sc.addOwnLeaf(t, org, oldOrg)
	sibling := sc.stub.addCertificate(org, sc.usCA.Leaf(t, "us-1", time.Now().Add(20*24*time.Hour)))
	sc.stub.link(org, "shop.example.org", sibling)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, "shop.example.org")
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(oldOrg)})
	sc.stub.fail(http.MethodDelete, "/certificates/", http.StatusBadRequest, 1)

	require.NoError(t, runCleanup(t, sc.stub, sc.cleanupConfig()).err)

	var lists, reads int

	for _, c := range sc.stub.requestsBy("cleanup") {
		switch {
		case c.method == http.MethodGet && strings.HasSuffix(c.path, "/certificates") && strings.Contains(c.path, org):
			lists++
		case c.method == http.MethodGet && c.hostname == "shop.example.org":
			reads++
		}
	}

	require.Equal(t, 2, lists, "two passes cleared example.org")
	assert.Equal(t, 1, reads, "the served hostname is read once")
	assert.Empty(t, sc.stub.owned(org, "eu-1"))
}

// TestCleanupRetriesARefusedDeleteOffTheAllowlist refuses the first delete in a recorded zone off the allowlist, which
// cleanup covers through the record alone: the zone stays covered once its hostnames are forgotten, so a later pass
// deletes the leaf.
func TestCleanupRetriesARefusedDeleteOffTheAllowlist(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	sc.addOwnLeaf(t, org, oldOrg)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(oldOrg)})
	sc.stub.fail(http.MethodDelete, "/certificates/", http.StatusBadRequest, 1)

	cfg := sc.cleanupConfig()
	cfg.zones = []string{zoneName}

	require.NoError(t, runCleanup(t, sc.stub, cfg).err)
	assert.Empty(t, sc.stub.owned(org, "eu-1"), "the own leaf in the recorded zone off the allowlist is deleted")
}

// TestCleanupLeafAlreadyBeingDeleted makes no delete for an own leaf Cloudflare lists as being deleted, and exits zero.
func TestCleanupLeafAlreadyBeingDeleted(t *testing.T) {
	for _, status := range []cloudflare.Status{cloudflare.StatusPendingDeletion, cloudflare.StatusDeleted} {
		t.Run(string(status), func(t *testing.T) {
			sc := newScenario(t, 0)
			org := sc.stub.addZone(orgZoneName)
			createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
			own := sc.addOwnLeaf(t, org)
			sc.stub.setCertificateStatus(org, own, status)

			require.NoError(t, runCleanup(t, sc.stub, sc.cleanupConfig()).err)
			assert.Empty(t, sc.stub.writes("cleanup"))
		})
	}
}

// TestCleanupLeafLinkedToAnUnknownHostname gives up once a pass ends past the limit without progress, naming the leaf a
// hostname neither the record nor any route names still links.
func TestCleanupLeafLinkedToAnUnknownHostname(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	own := sc.addOwnLeaf(t, org, "lost.example.org")

	r := runCleanup(t, sc.stub, sc.cleanupConfig())

	require.ErrorIs(t, r.err, cleanup.ErrLeft)
	require.ErrorContains(t, r.err, "leaf "+own+" in example.org")
	assert.Equal(t, []map[string]string{{
		"zone": orgZoneName, "certificate_id": own, "reason": "leaf still linked, or its delete failed",
	}}, r.warnings(t))
}

// TestCleanupOneZoneForbidden clears the zone the token may change and fails naming the one it's refused in.
func TestCleanupOneZoneForbidden(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	sc.addOwnLeaf(t, sc.zone, api)
	sc.addOwnLeaf(t, org, oldOrg)
	writeRecord(t, sc.c, sc.eu, map[string]string{zoneName: recordOf(api), orgZoneName: recordOf(oldOrg)})
	sc.stub.fail("", "zones/"+org+"/", http.StatusForbidden, -1)

	r := runCleanup(t, sc.stub, sc.cleanupConfig())

	require.ErrorIs(t, r.err, cleanup.ErrLeft)
	assert.Empty(t, sc.stub.owned(sc.zone, "eu-1"), "example.com is cleared")
	assert.Empty(t, sc.stub.linked(sc.zone))

	warnings := r.warnings(t)
	require.NotEmpty(t, warnings)

	for _, w := range warnings {
		assert.Equal(t, orgZoneName, w["zone"], "only example.org is left: %v", w)
	}

	assert.Contains(t, warnings, map[string]string{"zone": orgZoneName, "reason": "certificate list failed"})
	assert.Contains(t, warnings, map[string]string{"zone": orgZoneName, "hostname": oldOrg, "reason": "read failed"})
}

// TestCleanupZoneListingFails writes nothing in a pass whose zone listing fails, and clears on the next.
func TestCleanupZoneListingFails(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	sc.addOwnLeaf(t, org, oldOrg)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(oldOrg)})
	sc.stub.fail(http.MethodGet, "zones", http.StatusBadRequest, 1)

	require.NoError(t, runCleanup(t, sc.stub, sc.cleanupConfig()).err)

	calls := sc.stub.requests()
	listings := slices.IndexFunc(calls[1:], func(c stubCall) bool { return c.path == "zones" })
	require.GreaterOrEqual(t, listings, 0, "a second pass listed the zones")
	assert.Equal(t, http.StatusBadRequest, calls[0].status, "the first listing failed")

	for _, c := range calls[:listings+1] {
		assert.Equal(t, http.MethodGet, c.method, "no write before the next listing: %+v", c)
	}

	assert.Empty(t, sc.stub.owned(org, "eu-1"))
}

// TestCleanupNothingToClear exits zero without any Cloudflare write when nothing of this cluster's is left.
func TestCleanupNothingToClear(t *testing.T) {
	sc := newScenario(t, 0)
	sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	sc.stub.addCertificate(sc.zone, sc.usCA.Leaf(t, "us-1", time.Now().Add(20*24*time.Hour)))

	require.NoError(t, runCleanup(t, sc.stub, sc.cleanupConfig()).err)
	assert.Empty(t, sc.stub.writes(""))
}

// TestCleanupResumesAfterAStop stops a run, as a signal would, once it has cleared example.net, voiding and forgetting
// its recorded hostnames, and before it finishes example.org: a rerun reads only the hostnames still recorded, makes no
// link write for those the first run voided and forgot, and none for those it voided in example.org, which stay
// recorded while its leaf is left.
func TestCleanupResumesAfterAStop(t *testing.T) {
	const netZoneName = "example.net"

	sc := newScenario(t, 0)
	net := sc.stub.addZone(netZoneName)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)

	var netHostnames []string

	for i := range 5 {
		netHostnames = append(netHostnames, fmt.Sprintf("h%02d.example.net", i))
	}

	orgHostnames := hostnamesIn(10)

	sc.addOwnLeaf(t, net, netHostnames...)
	sc.addOwnLeaf(t, org, orgHostnames...)
	writeRecord(t, sc.c, sc.eu, map[string]string{
		netZoneName: recordOf(netHostnames...),
		orgZoneName: recordOf(orgHostnames...),
	})

	cfg := sc.cleanupConfig()
	cfg.rate = 10

	first := startCleanup(t, sc.stub, cfg)

	require.Eventually(t, func() bool {
		_, ok := recordData(t, sc.c, sc.eu)[netZoneName]

		return !ok
	}, eventually, poll, "the first run never cleared example.net")

	first.cancel(&cli.SignalError{Signal: syscall.SIGTERM})
	require.ErrorIs(t, first.wait(t), kernelrun.ErrInterrupted)

	firstVoids := sc.stub.cleanupVoids()
	still := strings.Fields(recordData(t, sc.c, sc.eu)[orgZoneName])
	require.Equal(t, orgHostnames, still, "nothing in example.org is forgotten while its leaf is left")
	require.NotEmpty(t, sc.stub.owned(org, "eu-1"), "stopped before example.org was cleared")

	requests := len(sc.stub.requests())

	cfg.rate = 0
	require.NoError(t, runCleanup(t, sc.stub, cfg).err)

	var reread, revoided []string

	for _, c := range sc.stub.requests()[requests:] {
		switch {
		case c.method == http.MethodGet && c.hostname != "":
			reread = append(reread, c.hostname)
		case c.method == http.MethodPut && c.status < 300:
			revoided = append(revoided, c.hostname)
		}
	}

	assert.ElementsMatch(t, still, reread, "only the hostnames still recorded are read")

	for _, h := range revoided {
		assert.NotContains(t, netHostnames, h, "no link write for a hostname the first run voided and forgot")
		assert.NotContains(t, firstVoids, h, "no link write for a hostname the first run voided")
	}

	assert.Empty(t, sc.stub.owned(net, "eu-1"))
	assert.Empty(t, sc.stub.owned(org, "eu-1"))
	assert.Nil(t, recordData(t, sc.c, sc.eu), "the emptied record is deleted")
}

// TestCleanupRerunCoversARecordedZoneWithALeafLeft gives up in a recorded zone off the allowlist whose leaf a hostname
// nothing names still links: the voided hostname stays recorded, so once that link is voided by hand a rerun still
// covers the zone and deletes the leaf.
func TestCleanupRerunCoversARecordedZoneWithALeafLeft(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	sc.addOwnLeaf(t, org, oldOrg, "lost.example.org")
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(oldOrg)})

	cfg := sc.cleanupConfig()
	cfg.zones = []string{zoneName}

	first := runCleanup(t, sc.stub, cfg)
	require.ErrorIs(t, first.err, cleanup.ErrLeft, "the first run gives up, naming the leaf lost.example.org pins")
	assert.Equal(t, map[string]string{orgZoneName: recordOf(oldOrg)}, recordData(t, sc.c, sc.eu),
		"the voided hostname stays recorded while its leaf is left")

	// As docs/operations.md says: void the unknown hostname in the dashboard, then rerun.
	sc.stub.void(org, "lost.example.org")

	writes := len(sc.stub.writes("cleanup"))

	require.NoError(t, runCleanup(t, sc.stub, cfg).err)
	assert.Empty(t, sc.stub.owned(org, "eu-1"), "the rerun deletes the own leaf in example.org")
	assert.Nil(t, recordData(t, sc.c, sc.eu), "the emptied record is deleted")

	for _, c := range sc.stub.writes("cleanup")[writes:] {
		assert.NotEqual(t, http.MethodPut, c.method, "no link write for the hostname the first run voided: %+v", c)
	}
}

// TestCleanupKeepsARecordThatNamesSomething exits non-zero with a hostname whose void keeps failing still recorded, and
// keeps the record.
func TestCleanupKeepsARecordThatNamesSomething(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	sc.addOwnLeaf(t, org, oldOrg)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(oldOrg)})
	sc.stub.fail(http.MethodPut, "/origin_tls_client_auth/hostnames", http.StatusBadRequest, -1)

	r := runCleanup(t, sc.stub, sc.cleanupConfig())

	require.ErrorIs(t, r.err, cleanup.ErrLeft)
	assert.Equal(t, map[string]string{orgZoneName: recordOf(oldOrg)}, recordData(t, sc.c, sc.eu))
	assert.Contains(
		t,
		r.warnings(t),
		map[string]string{"zone": orgZoneName, "hostname": oldOrg, "reason": "void failed"},
	)
}

// kernelApp builds a kernel as app.New does, with the test's settings and logs.
func kernelApp(s *stub, logs io.Writer) kernel.App {
	return kernel.New(kernel.Options{
		Format: log.FormatJSON,
		Config: app.Config,
		Shared: fx.Options(
			log.WithDestination(logs),
			kube.WithSettings(fastLease),
			cloudflare.WithSettings(cloudflare.Settings{BaseURL: s.baseURL()}),
			cleanup.WithSettings(fastCleanup),
			controller.WithSettings(controller.Settings{ActivationPoll: activationPoll, SkipNameValidation: true}),
			metric.WithMeterProvider(sdkmetric.NewMeterProvider()),
			app.InfrastructureModules(),
			app.DomainModules(),
			app.ServiceModules(),
		),
	})
}

// execute runs args through cli.Execute, as main does, on a tree holding the cleanup and run commands as cmd registers
// them, and sends the exit status. Cancelling ctx with a *cli.SignalError stops it as that signal would.
func execute(ctx context.Context, k kernel.App, args ...string) <-chan int {
	root := k.RootCommand(app.Name, "test")
	root.AddCommand(
		k.Command("cleanup", "", cleanup.ProvideRunner()),
		k.Command("run", "", controller.ProvideRunner(), httpserver.ProvideRunner(metrics.Name),
			httphealth.ProvideRunner()),
	)
	root.SetArgs(args)
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)

	code := make(chan int, 1)

	go func() { code <- cli.Execute(ctx, root) }()

	return code
}

// TestCleanupInterruptedBySIGTERM stops cleanup with SIGTERM part-way through a pass: it releases the lease and exits
// with status 143.
func TestCleanupInterruptedBySIGTERM(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone(orgZoneName)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)

	hostnames := hostnamesIn(20)
	sc.addOwnLeaf(t, org, hostnames...)
	writeRecord(t, sc.c, sc.eu, map[string]string{orgZoneName: recordOf(hostnames...)})

	cfg := sc.cleanupConfig()
	cfg.rate = 5
	logs := &testLog{}

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("cleanup logs:\n%s", logs.String())
		}
	})

	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	code := execute(ctx, kernelApp(sc.stub, logs), "cleanup", "--config", writeConfig(t, cfg))

	require.Eventually(t, func() bool { return len(sc.stub.cleanupVoids()) > 0 }, eventually, poll)
	cancel(&cli.SignalError{Signal: syscall.SIGTERM})

	select {
	case got := <-code:
		assert.Equal(t, 143, got)
	case <-time.After(eventually):
		require.FailNow(t, "cleanup didn't exit")
	}

	assert.Empty(t, holder(leaseIn(t, sc.c, sc.eu)), "the lease is released")
	assert.Less(t, len(sc.stub.cleanupVoids()), len(hostnames), "stopped part-way")
}

// TestRunExitsZeroOnSIGTERM stops run with SIGTERM once it leads: a clean stop, exiting zero.
func TestRunExitsZeroOnSIGTERM(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)

	logs := &testLog{}

	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)

	code := execute(ctx, kernelApp(sc.stub, logs), "run", "--config", writeConfig(t, sc.eu1()))

	require.Eventually(t, func() bool {
		var l coordinationv1.Lease

		err := sc.c.client.Get(t.Context(), client.ObjectKey{Namespace: sc.eu, Name: kube.DefaultLeaderElectionID}, &l)

		return err == nil && holder(&l) != ""
	}, eventually, poll, "run never led")

	cancel(&cli.SignalError{Signal: syscall.SIGTERM})

	select {
	case got := <-code:
		assert.Equal(t, 0, got, "logs:\n%s", logs.String())
	case <-time.After(eventually):
		require.FailNow(t, "run didn't exit")
	}
}
