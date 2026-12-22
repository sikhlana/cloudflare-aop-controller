package integration_test

import (
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/app"
)

// controlPlane is the kube-apiserver and etcd every test in the package shares, started by the first test that needs
// it and stopped by TestMain. Each test works in a namespace of its own.
var controlPlane struct {
	once       sync.Once
	env        *envtest.Environment
	config     *rest.Config
	kubeconfig string
	err        error
}

// TestMain installs the process-wide loggers once, as the program's one app does, before any test builds the several
// apps its replicas run, then stops the shared control plane.
func TestMain(m *testing.M) {
	if err := fx.New(fx.NopLogger, fx.Supply(slog.New(slog.DiscardHandler)), app.ProcessLoggers()).Err(); err != nil {
		panic(err)
	}

	m.Run()

	if controlPlane.env != nil {
		_ = controlPlane.env.Stop()
	}

	if controlPlane.kubeconfig != "" {
		_ = os.RemoveAll(filepath.Dir(controlPlane.kubeconfig))
	}
}

// cluster is one test's view of the shared control plane: a client and a namespace of its own.
type cluster struct {
	config     *rest.Config
	kubeconfig string
	client     client.Client
	namespace  string
}

// startCluster skips the test under -short; otherwise it starts the shared control plane on first use, with Gateway
// API's standard CRDs installed from the gateway-api module, and creates a namespace for the test.
func startCluster(t *testing.T) cluster {
	t.Helper()

	if testing.Short() {
		t.Skip("starts a kube-apiserver and etcd")
	}

	controlPlane.once.Do(func() { startControlPlane(t) })
	require.NoError(t, controlPlane.err, "starting envtest: run `make install` to fetch its binaries")

	c, err := client.New(controlPlane.config, client.Options{Scheme: testScheme(t)})
	require.NoError(t, err)

	ns := &corev1.Namespace{GenerateName: "test-"}
	require.NoError(t, c.Create(t.Context(), ns))

	return cluster{
		config:     controlPlane.config,
		kubeconfig: controlPlane.kubeconfig,
		client:     c,
		namespace:  ns.Name,
	}
}

func startControlPlane(t *testing.T) {
	t.Helper()

	out, err := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Dir}}", "sigs.k8s.io/gateway-api").
		Output()
	if err != nil {
		controlPlane.err = err

		return
	}

	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join(strings.TrimSpace(string(out)), "config", "crd", "standard")},
		ErrorIfCRDPathMissing: true,
	}

	controlPlane.config, controlPlane.err = env.Start()

	if controlPlane.err != nil {
		return
	}

	controlPlane.env = env

	dir, err := os.MkdirTemp("", "envtest-kubeconfig-") //nolint:usetesting // Outlives the test that starts it.
	if err != nil {
		controlPlane.err = err

		return
	}

	controlPlane.kubeconfig = filepath.Join(dir, "kubeconfig")
	controlPlane.err = os.WriteFile(controlPlane.kubeconfig, env.KubeConfig, 0o600)
}

// testScheme holds the types the tests create: Kubernetes' own and Gateway API v1.
func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, gatewayv1.Install(scheme))

	return scheme
}
