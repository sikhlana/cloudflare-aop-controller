package config_test

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"

	"go.saifmahmud.name/pkg/http/httphealth"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cleanup"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/config"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/config/configtest"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/controller"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/links"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/metrics"
)

const name = "cloudflare-aop-controller"

// sections is every section Provide hands to the graph.
type sections struct {
	clusterName leaves.ClusterName
	cloudflare  cloudflare.Config
	gateways    discovery.Config
	caSecret    kube.CASecretConfig
	trustBundle kube.TrustBundleConfig
	kubernetes  kube.Config
	election    kube.LeaderElectionConfig
	record      links.RecordConfig
	timing      controller.TimingConfig
	leaves      leaves.Config
	metrics     metrics.Config
	health      httphealth.Config
	cleanup     cleanup.Config
}

func load(t *testing.T, file string) sections {
	t.Helper()

	var s sections

	fxtest.New(t,
		config.Provide(name, file),
		fx.Populate(
			&s.clusterName, &s.cloudflare, &s.gateways, &s.caSecret, &s.trustBundle, &s.kubernetes,
			&s.election, &s.record, &s.timing, &s.leaves, &s.metrics, &s.health, &s.cleanup,
		),
	).RequireStart().RequireStop()

	return s
}

func loadErr(file string, extra ...fx.Option) error {
	return fx.New(append([]fx.Option{
		fx.NopLogger,
		config.Provide(name, file),
		fx.Invoke(func(leaves.ClusterName) {}),
	}, extra...)...).Err()
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func TestConfigDefaults(t *testing.T) {
	configtest.LeakDeveloperEnv(t)
	file := configtest.Isolate(t)
	configtest.SetRequired(t)

	s := load(t, file)

	assert.Equal(t, leaves.ClusterName("eu-1"), s.clusterName)
	assert.True(t, s.cloudflare.APIToken.IsSet())
	assert.Empty(t, s.cloudflare.Zones, "no allowlist manages every zone the token lists")
	assert.Empty(t, s.cloudflare.ClearZones, "no zone is listed for clearing")
	assert.InDelta(t, 1.0, s.cloudflare.RequestsPerSecond, 0)
	assert.Empty(t, s.gateways.GatewayClasses, "no filter considers every GatewayClass")
	assert.Equal(t, kube.CASecretConfig{Name: "cluster-ca"}, s.caSecret)
	assert.Equal(t, kube.TrustBundleConfig{Name: "trusted-siblings", Key: "ca.crt"}, s.trustBundle)
	assert.Empty(t, s.kubernetes.Namespace, "the in-cluster namespace is detected at run time")
	assert.Equal(t, kube.LeaderElectionConfig{Enabled: true, ID: "cloudflare-aop-controller"}, s.election)
	assert.Equal(t, links.RecordConfig{Name: "cloudflare-aop-controller-record"}, s.record)
	assert.Equal(t, controller.TimingConfig{
		ResyncInterval:         10 * time.Minute,
		AdoptedRecheckInterval: time.Minute,
	}, s.timing)
	assert.Equal(t, leaves.Config{Lifetime: 30 * 24 * time.Hour, RenewBefore: 10 * 24 * time.Hour}, s.leaves)
	assert.Equal(t, 8090, s.metrics.Port)
	assert.Equal(t, 9090, s.health.Port)
	assert.Equal(t, cleanup.Config{}, s.cleanup, "cleanup stops no Deployment and waits for nothing")
}

// TestConfigCleanupFromTheEnvironment sets the cleanup settings as the chart does on its uninstall hook Job, in the
// environment.
func TestConfigCleanupFromTheEnvironment(t *testing.T) {
	file := configtest.Isolate(t)
	configtest.SetRequired(t)
	t.Setenv("CLOUDFLARE_AOP_CONTROLLER_CLEANUP_DEPLOYMENT", "aop-cloudflare-aop-controller")
	t.Setenv("CLOUDFLARE_AOP_CONTROLLER_CLEANUP_STOP_WAIT", "30s")

	assert.Equal(t, cleanup.Config{Deployment: "aop-cloudflare-aop-controller", StopWait: 30 * time.Second},
		load(t, file).cleanup)
}

func TestConfigClearZonesApartFromTheAllowlist(t *testing.T) {
	file := configtest.Isolate(t)
	configtest.SetRequired(t)
	t.Setenv(configtest.EnvPrefix+"CLOUDFLARE_ZONES", "example.com")
	t.Setenv(configtest.EnvPrefix+"CLOUDFLARE_CLEAR_ZONES", "example.org, example.net")

	s := load(t, file)

	assert.Equal(t, []string{"example.com"}, s.cloudflare.Zones)
	assert.Equal(t, []string{"example.org", "example.net"}, s.cloudflare.ClearZones)
}

func TestConfigEnvOverridesFile(t *testing.T) {
	file := configtest.Isolate(t)
	configtest.SetRequired(t)
	writeFile(t, file, "timing:\n  resync_interval: 10m\n")
	t.Setenv(configtest.EnvPrefix+"TIMING_RESYNC_INTERVAL", "5m")

	assert.Equal(t, 5*time.Minute, load(t, file).timing.ResyncInterval)
}

func TestConfigRejects(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		file    string
		wantKey string
		// want is the sentinel a Validate method returns; nil for a failed validate tag.
		want error
	}{
		{
			name:    "missing cluster name",
			env:     map[string]string{"CLUSTER_NAME": ""},
			wantKey: "cluster_name",
		},
		{
			name:    "invalid cluster name",
			env:     map[string]string{"CLUSTER_NAME": "EU_1"},
			wantKey: "cluster_name",
			want:    leaves.ErrInvalidClusterName,
		},
		{
			name:    "missing api token",
			env:     map[string]string{"CLOUDFLARE_API_TOKEN": ""},
			wantKey: "cloudflare.api_token",
			want:    cloudflare.ErrMissingAPIToken,
		},
		{
			name:    "no request rate",
			env:     map[string]string{"CLOUDFLARE_REQUESTS_PER_SECOND": "0"},
			wantKey: "cloudflare.requests_per_second",
		},
		{
			name:    "missing ca secret",
			env:     map[string]string{"CA_SECRET_NAME": ""},
			wantKey: "ca_secret.name",
		},
		{
			name:    "missing trust bundle",
			env:     map[string]string{"TRUST_BUNDLE_NAME": ""},
			wantKey: "trust_bundle.name",
		},
		{
			name:    "renewal point not below the lifetime",
			env:     map[string]string{"LEAVES_LIFETIME": "720h", "LEAVES_RENEW_BEFORE": "720h"},
			wantKey: "leaves.renew_before",
			want:    leaves.ErrRenewBeforeNotBelowLifetime,
		},
		{
			name:    "adopted re-check above the resync",
			env:     map[string]string{"TIMING_RESYNC_INTERVAL": "10m", "TIMING_ADOPTED_RECHECK_INTERVAL": "15m"},
			wantKey: "timing.adopted_recheck_interval",
			want:    controller.ErrRecheckAboveResync,
		},
		{
			name:    "leader election without an id",
			file:    "leader_election:\n  enabled: true\n  id: \"\"\n",
			wantKey: "leader_election.id",
		},
		{
			name: "zone both allowed and listed for clearing",
			env: map[string]string{
				"CLOUDFLARE_ZONES":       "example.com, example.org",
				"CLOUDFLARE_CLEAR_ZONES": "example.org",
			},
			wantKey: "cloudflare.clear_zones",
			want:    cloudflare.ErrClearedZoneAllowed,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configtest.LeakDeveloperEnv(t)
			file := configtest.Isolate(t)
			configtest.SetRequired(t)

			for k, v := range tt.env {
				t.Setenv(configtest.EnvPrefix+k, v)
			}

			if tt.file != "" {
				writeFile(t, file, tt.file)
			}

			err := loadErr(file)
			require.ErrorContains(t, err, tt.wantKey+": ")

			if tt.want != nil {
				require.ErrorIs(t, err, tt.want)
				assert.ErrorContains(t, err, tt.wantKey+": "+tt.want.Error())
			}
		})
	}
}

// TestConfigReportsEverySection breaks a tag in one section and a section's own rule in several others, and checks
// one load reports them all, each under its key: every section owns its rules, and the validator's walk reaches each
// section's Validate on its own, with no root method to list them.
func TestConfigReportsEverySection(t *testing.T) {
	file := configtest.Isolate(t)
	configtest.SetRequired(t)

	for k, v := range map[string]string{
		"CA_SECRET_NAME":                  "",
		"CLUSTER_NAME":                    "EU_1",
		"CLOUDFLARE_API_TOKEN":            "",
		"LEAVES_LIFETIME":                 "720h",
		"LEAVES_RENEW_BEFORE":             "720h",
		"TIMING_RESYNC_INTERVAL":          "10m",
		"TIMING_ADOPTED_RECHECK_INTERVAL": "15m",
	} {
		t.Setenv(configtest.EnvPrefix+k, v)
	}

	err := loadErr(file)
	require.ErrorContains(t, err, "ca_secret.name: fails required")
	require.ErrorContains(t, err, "cluster_name: "+leaves.ErrInvalidClusterName.Error())
	require.ErrorContains(t, err, "cloudflare.api_token: "+cloudflare.ErrMissingAPIToken.Error())
	require.ErrorContains(t, err, "leaves.renew_before: "+leaves.ErrRenewBeforeNotBelowLifetime.Error())
	require.ErrorContains(t, err, "timing.adopted_recheck_interval: "+controller.ErrRecheckAboveResync.Error())
}

// TestConfigNeverShowsToken fails the load in several ways with a token set, inline or as a malformed file URI, and
// checks that neither the error nor anything the loader logged contains it.
func TestConfigNeverShowsToken(t *testing.T) {
	const token = "cf-token-that-must-never-show"

	tests := []struct {
		name  string
		token string
		env   map[string]string
		file  string
	}{
		{name: "invalid setting beside an inline token", token: token, env: map[string]string{"CLUSTER_NAME": "EU_1"}},
		{name: "undecodable setting beside an inline token", token: token, env: map[string]string{
			"TIMING_RESYNC_INTERVAL": "soon",
		}},
		{name: "unknown file key beside an inline token", token: token, file: "cloudflare:\n  api_tokn: x\n"},
		{
			name: "inline token in the file",
			env:  map[string]string{"CLUSTER_NAME": "EU_1"},
			file: "cloudflare:\n  api_token: " + token + "\n",
		},
		{name: "malformed token file uri", token: "file://" + token + "/token"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := configtest.Isolate(t)
			configtest.SetRequired(t)
			t.Setenv(configtest.EnvPrefix+"CLOUDFLARE_API_TOKEN", tt.token)

			for k, v := range tt.env {
				t.Setenv(configtest.EnvPrefix+k, v)
			}

			if tt.file != "" {
				writeFile(t, file, tt.file)
			}

			var logs bytes.Buffer

			logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

			err := loadErr(file, fx.Supply(logger))
			require.Error(t, err)
			assert.NotContains(t, err.Error(), token)
			assert.NotContains(t, logs.String(), token)
		})
	}
}

// TestConfigtestIsolate shows Isolate keeps a developer's exported settings and config file out of a test.
func TestConfigtestIsolate(t *testing.T) {
	configtest.LeakDeveloperEnv(t)

	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "."+name+".yaml"), "timing:\n  resync_interval: 1m\n")
	t.Chdir(dir)

	file := configtest.Isolate(t)
	configtest.SetRequired(t)

	s := load(t, file)

	assert.Equal(t, 8090, s.metrics.Port, "the leaked metrics port is kept out")
	assert.Equal(t, 10*time.Minute, s.timing.ResyncInterval, "the working directory's config file is never read")
}
