// Package configtest isolates tests from the operator config and telemetry settings the caller's environment holds,
// and gives them the settings the config requires.
package configtest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// EnvPrefix starts the name of every environment variable the config reads.
const EnvPrefix = "CLOUDFLARE_AOP_CONTROLLER_"

// otelPrefix starts the name of every OpenTelemetry variable telemetry reads.
const otelPrefix = "OTEL_"

// Isolate unsets every EnvPrefix and OTEL_ variable, restoring them once the test ends, and returns the path of an
// empty config file, the only file the config reads when the test passes it to config.Provide or app.Config. Set the
// variables the test needs after calling it.
func Isolate(t *testing.T) string {
	t.Helper()

	for _, kv := range os.Environ() { //nolint:forbidigo // Reads the caller's environment only to keep it out.
		k, _, _ := strings.Cut(kv, "=")

		if !strings.HasPrefix(k, EnvPrefix) && !strings.HasPrefix(k, otelPrefix) {
			continue
		}

		t.Setenv(k, "")
		require.NoError(t, os.Unsetenv(k))
	}

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, nil, 0o600))

	return path
}

// SetRequired sets the settings that have no default, for cluster eu-1 with an inline test token, the CA Secret
// cluster-ca and the trust bundle trusted-siblings, each in the controller's namespace. Call it after Isolate.
func SetRequired(t *testing.T) {
	t.Helper()

	t.Setenv(EnvPrefix+"CLUSTER_NAME", "eu-1")
	t.Setenv(EnvPrefix+"CLOUDFLARE_API_TOKEN", "test-token")
	t.Setenv(EnvPrefix+"CA_SECRET_NAME", "cluster-ca")
	t.Setenv(EnvPrefix+"TRUST_BUNDLE_NAME", "trusted-siblings")
}

// LeakDeveloperEnv sets variables a developer's .envrc might export, as direnv exec passes them on, for tests showing
// that Isolate keeps them out. Call it before Isolate.
func LeakDeveloperEnv(t *testing.T) {
	t.Helper()

	t.Setenv(EnvPrefix+"METRICS_PORT", "8091")
	t.Setenv(EnvPrefix+"LEAVES_LIFETIME", "1h")
	t.Setenv("OTEL_TRACES_EXPORTER", "bogus")
}
