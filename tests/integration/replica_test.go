package integration_test

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.uber.org/fx"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"go.saifmahmud.name/pkg/http/httphealth"
	"go.saifmahmud.name/pkg/http/httpserver"
	"go.saifmahmud.name/pkg/kernelrun"
	"go.saifmahmud.name/pkg/telemetry/metric"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/app"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/config/configtest"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/controller"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/metrics"
)

// fastLease shortens leader election so tests see leases taken, renewed and lost in seconds.
var fastLease = kube.Settings{
	LeaseDuration: 2 * time.Second,
	RenewDeadline: time.Second,
	RetryPeriod:   200 * time.Millisecond,
}

// eventually is how long a test waits for a replica to reach a state.
const eventually = 30 * time.Second

// activationPoll is how often a replica re-reads a link it wrote until it's active.
const activationPoll = 200 * time.Millisecond

// replica is one controller process: run's graph against the test's cluster, isolated from the caller's environment.
type replica struct {
	manager manager.Manager
	probes  *httphealth.Handler
	metrics *httpserver.Server
	release func()
	cancel  context.CancelFunc
	logs    *testLog

	// finished closes once the run has returned, with err holding what it returned.
	finished chan struct{}
	err      error
}

// configure points every replica the test starts at the cluster, isolated from the caller's environment, and returns
// the config file they load: cluster eu-1 in the test's namespace, with the defaults.
func configure(t *testing.T, c cluster) string {
	t.Helper()

	isolate(t, c)

	return writeConfig(t, controllerConfig{cluster: "eu-1", namespace: c.namespace})
}

// isolate keeps the caller's environment out of every replica the test starts, and points them at the cluster.
func isolate(t *testing.T, c cluster) {
	t.Helper()

	configtest.Isolate(t)
	t.Setenv("KUBECONFIG", c.kubeconfig)
}

// controllerConfig is what a test sets in one controller's config file; zero fields take writeConfig's defaults.
type controllerConfig struct {
	cluster        string
	namespace      string
	gatewayClasses []string
	zones          []string
	clearZones     []string
	resync         time.Duration
	recheck        time.Duration

	// rate is the Cloudflare calls per second; zero means 200.
	rate float64

	// electionOff turns leader election off.
	electionOff bool

	// tokenName, when set, names the token in place of the cluster, so two replicas' calls can be told apart.
	tokenName string
}

func (c controllerConfig) resyncOrDefault() time.Duration {
	return cmp.Or(c.resync, 2*time.Hour)
}

func (c controllerConfig) recheckOrDefault() time.Duration {
	return cmp.Or(c.recheck, time.Hour)
}

// token is the API token the controller's config gives it, which the stub sees on each of its calls.
func (c controllerConfig) token() string {
	return cmp.Or(c.tokenName, c.cluster) + "-token"
}

// writeConfig writes one controller's config file, as an operator would, and returns its path. Each controller reads
// its own through app.Config, the real loading path, with the caller's environment kept out by isolate.
func writeConfig(t *testing.T, c controllerConfig) string {
	t.Helper()

	config := fmt.Sprintf(`cluster_name: %s
cloudflare:
  api_token: %s
  requests_per_second: %g
  zones: [%s]
  clear_zones: [%s]
gateways:
  gateway_classes: [%s]
ca_secret:
  name: %s
trust_bundle:
  name: %s
kubernetes:
  namespace: %s
leader_election:
  enabled: %t
timing:
  resync_interval: %s
  adopted_recheck_interval: %s
metrics:
  host: 127.0.0.1
  port: 0
health:
  host: 127.0.0.1
  port: 0
`, c.cluster, c.token(), cmp.Or(c.rate, 200), strings.Join(c.zones, ", "), strings.Join(c.clearZones, ", "),
		strings.Join(c.gatewayClasses, ", "), caSecretName, bundleName, c.namespace, !c.electionOff,
		c.resyncOrDefault(), c.recheckOrDefault())

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))

	return path
}

// replicaOptions are what a test sets about a replica beyond its config file.
type replicaOptions struct {
	stub   *stub
	clock  *testClock
	reader *sdkmetric.ManualReader
}

type replicaOption func(*replicaOptions)

// withStub points the replica's Cloudflare client at s. Without it, each replica gets an empty stub of its own.
func withStub(s *stub) replicaOption {
	return func(o *replicaOptions) { o.stub = s }
}

// withClock gives the replica's reconciler c's clock.
func withClock(c *testClock) replicaOption {
	return func(o *replicaOptions) { o.clock = c }
}

// withReader gives the replica a MeterProvider of its own on r, in place of the app's on the shared Prometheus
// registry, so a test running several controllers reads each one's metrics apart.
func withReader(r *sdkmetric.ManualReader) replicaOption {
	return func(o *replicaOptions) { o.reader = r }
}

// startReplica builds run's graph and returns once it's built, holding its runners until release is called, so the
// test can see the replica before its manager starts. Cancelling ends the run. Its logs are shown if the test fails.
func startReplica(t *testing.T, file string, opts ...replicaOption) *replica {
	t.Helper()

	var o replicaOptions

	for _, opt := range opts {
		opt(&o)
	}

	if o.stub == nil {
		o.stub = newStub(t, 0)
	}

	if o.clock == nil {
		o.clock = &testClock{}
	}

	ctx, cancel := context.WithCancel(t.Context())
	released := make(chan struct{})
	logs := &testLog{}
	r := &replica{
		release:  sync.OnceFunc(func() { close(released) }),
		cancel:   cancel,
		logs:     logs,
		finished: make(chan struct{}),
	}
	built := make(chan struct{})

	graph := []fx.Option{
		fx.Supply(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))),
		app.Config(file),
		kube.WithSettings(fastLease),
		cloudflare.WithSettings(cloudflare.Settings{BaseURL: o.stub.baseURL()}),
		controller.WithSettings(controller.Settings{
			Now:            o.clock.Now,
			ActivationPoll: activationPoll,
			// Every replica in the test binary registers the zone controller in one process.
			SkipNameValidation: true,
		}),
		controller.ProvideRunner(),
		httpserver.ProvideRunner(metrics.Name),
		httphealth.ProvideRunner(),
		fx.Invoke(fx.Annotate(func(m manager.Manager, h *httphealth.Handler, srv *httpserver.Server) {
			r.manager, r.probes, r.metrics = m, h, srv

			close(built)

			<-released
		}, fx.ParamTags(``, ``, httpserver.NameTag(metrics.Name)))),
	}

	if o.reader == nil {
		graph = append(graph, app.Modules())
	} else {
		graph = append(graph,
			metric.WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(o.reader))),
			app.InfrastructureModules(),
			app.DomainModules(),
			app.ServiceModules(),
		)
	}

	go func() {
		defer close(r.finished)

		r.err = kernelrun.Run(ctx, kernelrun.Options{}, graph...)
	}()

	t.Cleanup(func() {
		r.release()
		cancel()
		<-r.finished

		if t.Failed() {
			t.Logf("replica logs:\n%s", logs.String())
		}
	})

	select {
	case <-built:
	case <-r.finished:
		require.NoError(t, r.err)
		require.FailNow(t, "the replica's run returned before its graph was built")
	}

	return r
}

// readiness measures readiness through the replica's probes handler, which shares its health server's Checker.
func (r *replica) readiness(t *testing.T) int {
	t.Helper()

	rec := httptest.NewRecorder()
	r.probes.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", nil))

	return rec.Code
}

// liveness measures liveness through the replica's probes handler.
func (r *replica) liveness(t *testing.T) int {
	t.Helper()

	rec := httptest.NewRecorder()
	r.probes.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", nil))

	return rec.Code
}

// elected reports whether the replica holds the lease.
func (r *replica) elected() bool {
	select {
	case <-r.manager.Elected():
		return true
	default:
		return false
	}
}

// stop cancels the run and returns what it returned.
func (r *replica) stop(t *testing.T) error {
	t.Helper()

	r.cancel()

	return r.wait(t)
}

// wait returns what the run returned once it has, failing the test if it doesn't end in time.
func (r *replica) wait(t *testing.T) error {
	t.Helper()

	select {
	case <-r.finished:
		return r.err
	case <-time.After(eventually):
		require.FailNow(t, "the replica's run didn't return in time")

		return nil
	}
}

// testClock is a replica's clock: the real time, moved on by what the test has advanced it.
type testClock struct {
	offset atomic.Int64
}

// Now returns the clock's time.
func (c *testClock) Now() time.Time {
	return time.Now().Add(time.Duration(c.offset.Load()))
}

// advance moves the clock on by d.
func (c *testClock) advance(d time.Duration) {
	c.offset.Add(int64(d))
}

// testLog collects a replica's log lines, safe for its goroutines.
type testLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *testLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.Write(p)
}

func (l *testLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.buf.String()
}
