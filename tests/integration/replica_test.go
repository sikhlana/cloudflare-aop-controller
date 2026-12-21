package integration_test

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"go.saifmahmud.name/pkg/http/httphealth"
	"go.saifmahmud.name/pkg/http/httpserver"
	"go.saifmahmud.name/pkg/kernelrun"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/app"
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

// replica is one controller process: run's graph against the test's cluster, isolated from the caller's environment.
type replica struct {
	manager manager.Manager
	probes  *httphealth.Handler
	release func()
	cancel  context.CancelFunc

	// finished closes once the run has returned, with err holding what it returned.
	finished chan struct{}
	err      error
}

// configure points every replica the test starts at the cluster, through the environment the config reads, and
// returns the config file they load.
func configure(t *testing.T, c cluster) string {
	t.Helper()

	file := configtest.Isolate(t)
	configtest.SetRequired(t)
	t.Setenv("KUBECONFIG", c.kubeconfig)
	t.Setenv(configtest.EnvPrefix+"KUBERNETES_NAMESPACE", c.namespace)
	t.Setenv(configtest.EnvPrefix+"METRICS_HOST", "127.0.0.1")
	t.Setenv(configtest.EnvPrefix+"METRICS_PORT", "0")
	t.Setenv(configtest.EnvPrefix+"HEALTH_HOST", "127.0.0.1")
	t.Setenv(configtest.EnvPrefix+"HEALTH_PORT", "0")

	return file
}

// startReplica builds run's graph and returns once it's built, holding its runners until release is called, so the
// test can see the replica before its manager starts. Cancelling ends the run.
func startReplica(t *testing.T, file string) *replica {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	released := make(chan struct{})
	r := &replica{
		release:  sync.OnceFunc(func() { close(released) }),
		cancel:   cancel,
		finished: make(chan struct{}),
	}
	built := make(chan struct{})

	go func() {
		defer close(r.finished)

		r.err = kernelrun.Run(ctx, kernelrun.Options{},
			fx.Supply(slog.New(slog.DiscardHandler)),
			app.Config(file),
			app.Modules(),
			kube.WithSettings(fastLease),
			controller.ProvideRunner(),
			httpserver.ProvideRunner(metrics.Name),
			httphealth.ProvideRunner(),
			fx.Invoke(func(m manager.Manager, h *httphealth.Handler) {
				r.manager, r.probes = m, h

				close(built)

				<-released
			}),
		)
	}()

	t.Cleanup(func() {
		r.release()
		cancel()
		<-r.finished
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
