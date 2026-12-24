// Package chart_test checks the Helm chart against the release-distribution spec by rendering it with helm template,
// the helm that mise pins, and reading what it renders.
package chart_test

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8syaml "k8s.io/apimachinery/pkg/util/yaml"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/app"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/config/configtest"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/controller"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/links"
)

const (
	chartDir  = "../../charts/cloudflare-aop-controller"
	release   = "aop"
	namespace = "aop-system"

	// configKey is the config ConfigMap's key holding the controller's config file.
	configKey = "config.yaml"
)

// required are the values with no default.
var required = []string{
	"clusterName=eu-1",
	"caSecret.name=cluster-ca",
	"trustBundle.name=trusted-siblings",
	"cloudflare.apiTokenSecret.name=cloudflare-token",
}

// rendered is what helm template rendered: every object, by kind.
type rendered struct {
	t       *testing.T
	objects []*unstructured.Unstructured
}

// render runs helm template on the chart, or on a packaged chart, with the required values plus sets, and the
// values files given.
func render(t *testing.T, chart string, sets []string, valuesFiles ...string) rendered {
	t.Helper()

	return renderRelease(t, release, chart, sets, valuesFiles...)
}

// renderRelease renders as render does, for the release name.
func renderRelease(t *testing.T, name, chart string, sets []string, valuesFiles ...string) rendered {
	t.Helper()

	args := []string{"template", name, chart, "--namespace", namespace}

	for _, s := range append(slices.Clone(required), sets...) {
		args = append(args, "--set", s)
	}

	for _, f := range valuesFiles {
		args = append(args, "--values", f)
	}

	out := helm(t, args...)
	r := rendered{t: t}
	dec := k8syaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)

	for {
		var obj map[string]any

		err := dec.Decode(&obj)

		if errors.Is(err, io.EOF) {
			break
		}

		require.NoError(t, err)

		if len(obj) > 0 {
			r.objects = append(r.objects, &unstructured.Unstructured{Object: obj})
		}
	}

	return r
}

// helm runs helm with args and returns its standard output, failing the test with its output if it fails.
func helm(t *testing.T, args ...string) []byte {
	t.Helper()

	var stderr bytes.Buffer

	cmd := exec.CommandContext(t.Context(), "helm", args...)
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	require.NoError(t, err, "helm %s: %s%s", strings.Join(args, " "), out, stderr.String())

	return out
}

// all returns every object of kind, decoded into T.
func all[T any](r rendered, kind string) []T {
	r.t.Helper()

	var out []T

	for _, obj := range r.objects {
		if obj.GetKind() != kind {
			continue
		}

		var typed T
		require.NoError(r.t, runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &typed))

		out = append(out, typed)
	}

	return out
}

// one returns the only object of kind, decoded into T.
func one[T any](r rendered, kind string) T {
	r.t.Helper()

	objs := all[T](r, kind)
	require.Len(r.t, objs, 1, "one %s", kind)

	return objs[0]
}

// deployment returns the Deployment and its controller container.
func (r rendered) deployment() (appsv1.Deployment, corev1.Container) {
	r.t.Helper()

	d := one[appsv1.Deployment](r, "Deployment")
	require.Len(r.t, d.Spec.Template.Spec.Containers, 1)

	return d, d.Spec.Template.Spec.Containers[0]
}

// configFile writes the controller's config file, as the config ConfigMap holds it, and returns its path.
func (r rendered) configFile() string {
	r.t.Helper()

	cm := r.configMap()
	path := filepath.Join(r.t.TempDir(), configKey)
	require.NoError(r.t, os.WriteFile(path, []byte(cm.Data[configKey]), 0o600))

	return path
}

// configMap returns the ConfigMap the Deployment mounts its config file from.
func (r rendered) configMap() corev1.ConfigMap {
	r.t.Helper()

	d, _ := r.deployment()

	for _, v := range d.Spec.Template.Spec.Volumes {
		if v.ConfigMap == nil {
			continue
		}

		for _, cm := range all[corev1.ConfigMap](r, "ConfigMap") {
			if cm.Name == v.ConfigMap.Name {
				require.Contains(r.t, cm.Data, configKey)

				return cm
			}
		}
	}

	require.FailNow(r.t, "the Deployment mounts no rendered ConfigMap")

	return corev1.ConfigMap{}
}

// loaded is the controller config sections a test reads back.
type loaded struct {
	fx.In

	ClusterName leaves.ClusterName
	Cloudflare  cloudflare.Config
	CASecret    kube.CASecretConfig
	TrustBundle kube.TrustBundleConfig
	Record      links.RecordConfig
	Election    kube.LeaderElectionConfig
	Timing      controller.TimingConfig
	Leaves      leaves.Config
}

// load reads a config file through the controller's own loader and validator, with the environment kept out.
func load(t *testing.T, path string) loaded {
	t.Helper()

	configtest.Isolate(t)

	var l loaded

	require.NoError(t, fx.New(fx.NopLogger, app.Config(path), fx.Populate(&l)).Err())

	return l
}

func TestChartLints(t *testing.T) {
	args := []string{"lint", chartDir}

	for _, s := range required {
		args = append(args, "--set", s)
	}

	helm(t, args...)
}

func TestValuesReachTheConfig(t *testing.T) {
	r := render(t, chartDir, []string{"timing.resyncInterval=5m", "cloudflare.clearZones={example.org}"})

	l := load(t, r.configFile())

	assert.Equal(t, leaves.ClusterName("eu-1"), l.ClusterName)
	assert.Equal(t, 5*time.Minute, l.Timing.ResyncInterval)
	assert.Equal(t, []string{"example.org"}, l.Cloudflare.ClearZones)
}

// fromEnvironment are the settings the chart sets in a pod's environment, never in the config file: the controller's
// namespace, from the downward API, and the cleanup command's, on the uninstall hook Job.
var fromEnvironment = []string{"kubernetes.namespace", "cleanup.deployment", "cleanup.stop_wait"}

// TestEveryOperatorSettingIsAValue renders the chart with every value set, and checks that each setting
// docs/configuration.md lists reaches the controller's config file, which the controller's own loader accepts with the
// values given, except those the chart sets in the environment.
func TestEveryOperatorSettingIsAValue(t *testing.T) {
	r := render(t, chartDir, nil, "testdata/every-value.yaml")
	path := r.configFile()

	var file map[string]any
	require.NoError(t, k8syaml.Unmarshal([]byte(r.configMap().Data[configKey]), &file))

	for _, key := range documentedKeys(t) {
		_, ok := lookup(file, key)

		if slices.Contains(fromEnvironment, key) {
			assert.False(t, ok, "%s is set in the environment, never in the config file", key)

			continue
		}

		assert.True(t, ok, "%s isn't in the rendered config", key)
	}

	l := load(t, path)

	assert.Equal(t, []string{"example.com", "example.org"}, l.Cloudflare.Zones)
	assert.Equal(t, []string{"example.net"}, l.Cloudflare.ClearZones)
	assert.InDelta(t, 2.0, l.Cloudflare.RequestsPerSecond, 0)
	assert.Equal(t, kube.CASecretConfig{Namespace: "pki", Name: "cluster-ca"}, l.CASecret)
	assert.Equal(
		t,
		kube.TrustBundleConfig{Namespace: "trust", Name: "trusted-siblings", Key: "bundle.pem"},
		l.TrustBundle,
	)
	assert.Equal(t, links.RecordConfig{Name: "aop-record"}, l.Record)
	assert.Equal(t, kube.LeaderElectionConfig{Enabled: true, ID: "aop-lease"}, l.Election)
	assert.Equal(t, controller.TimingConfig{ResyncInterval: 5 * time.Minute, AdoptedRecheckInterval: 30 * time.Second},
		l.Timing)
	assert.Equal(t, leaves.Config{Lifetime: 480 * time.Hour, RenewBefore: 120 * time.Hour}, l.Leaves)

	_, container := r.deployment()

	var fromDownwardAPI bool

	for _, env := range container.Env {
		if env.Name == configtest.EnvPrefix+"KUBERNETES_NAMESPACE" {
			fromDownwardAPI = env.ValueFrom != nil && env.ValueFrom.FieldRef != nil &&
				env.ValueFrom.FieldRef.FieldPath == "metadata.namespace"
		}
	}

	assert.True(t, fromDownwardAPI, "the controller's namespace comes from the downward API")
}

func TestTokenIsMountedAsAFile(t *testing.T) {
	r := render(t, chartDir, nil)
	d, container := r.deployment()

	var volume string

	for _, v := range d.Spec.Template.Spec.Volumes {
		if v.Secret != nil && v.Secret.SecretName == "cloudflare-token" {
			volume = v.Name
		}
	}

	require.NotEmpty(t, volume, "the token Secret is a volume")

	var mountPath string

	for _, m := range container.VolumeMounts {
		if m.Name == volume {
			mountPath = m.MountPath
			assert.True(t, m.ReadOnly)
			assert.Empty(t, m.SubPath, "a subPath mount never sees a rotated token")
		}
	}

	require.NotEmpty(t, mountPath, "the token Secret is mounted")

	l := load(t, r.configFile())

	path, fromFile := l.Cloudflare.APIToken.Path()
	assert.True(t, fromFile, "the token setting is a file: URI")
	assert.Equal(t, filepath.Join(mountPath, "token"), path, "into the mounted Secret")

	assert.Empty(t, all[corev1.Secret](r, "Secret"), "the chart renders no Secret")

	for _, env := range container.Env {
		assert.NotContains(t, env.Name, "TOKEN", "no token in the environment")
	}
}

func TestRBACIsLeastPrivilege(t *testing.T) {
	r := render(t, chartDir, nil)
	d, _ := r.deployment()
	sa := d.Spec.Template.Spec.ServiceAccountName
	require.NotEmpty(t, sa)

	clusterRoles := bound(t, r, "ClusterRole", sa)
	roles := bound(t, r, "Role", sa)

	for _, role := range append(slices.Clone(clusterRoles), roles...) {
		for _, rule := range role.rules {
			assertNarrow(t, role.name, rule)
		}
	}

	for _, res := range []string{"gateways", "gatewayclasses", "httproutes", "grpcroutes"} {
		assert.True(t, allows(clusterRoles, "", "gateway.networking.k8s.io", res, "", "get", "list", "watch"), res)
	}

	assert.True(t, allows(clusterRoles, "", "", "namespaces", "", "get", "list", "watch"), "Namespace reads")
	assert.True(t, allows(clusterRoles, "", "", "events", "", "create", "patch"), "core Events in any namespace")
	assert.True(t, allows(clusterRoles, "", "events.k8s.io", "events", "", "create", "patch"),
		"events.k8s.io Events in any namespace")

	assert.True(t, allows(roles, namespace, "", "secrets", "cluster-ca", "get", "list", "watch"), "the CA Secret")
	assert.True(t, allows(roles, namespace, "", "configmaps", "trusted-siblings", "get", "list", "watch"),
		"the bundle ConfigMap")
	assert.True(t, allows(roles, namespace, "coordination.k8s.io", "leases", "", "get", "create", "update"),
		"the lease")

	record := release + "-cloudflare-aop-controller-record"
	assert.True(t, allows(roles, namespace, "", "configmaps", record, "get", "update"), "the record by name")
	assert.True(t, allows(roles, namespace, "", "configmaps", "", "create"), "creating the record")

	l := load(t, r.configFile())
	assert.Equal(t, record, l.Record.Name, "the record the RBAC names is the one the controller writes")

	t.Run("rules for the uninstall hook", func(t *testing.T) {
		assert.True(t, allows(roles, namespace, "apps", "deployments/scale", d.Name, "patch"),
			"scaling the release's Deployment by name")
		assert.True(t, allows(roles, namespace, "", "configmaps", record, "delete"), "deleting the record by name")
		assert.False(t, allows(roles, namespace, "apps", "deployments", d.Name, "patch"), "never the Deployment itself")
	})

	t.Run("hook off", func(t *testing.T) {
		off := render(t, chartDir, []string{"cleanup.onUninstall=false"})

		for _, role := range bound(t, off, "Role", sa) {
			for _, rule := range role.rules {
				assertNarrow(t, role.name, rule)
				assert.NotContains(t, rule.Resources, "deployments/scale", "%s scales the Deployment", role.name)

				if slices.Equal(rule.ResourceNames, []string{record}) {
					assert.Equal(t, []string{"get", "update"}, rule.Verbs, "the record's rule is as without the hook")
				}
			}
		}
	})
}

// assertNarrow checks a rule grants no wildcard, reads Secrets only by the CA Secret's name, writes no Gateway, route
// or Namespace, and touches ConfigMaps it doesn't name only to create one.
func assertNarrow(t *testing.T, role string, rule rbacv1.PolicyRule) {
	t.Helper()

	assert.NotContains(t, rule.APIGroups, "*", "%s grants every API group", role)
	assert.NotContains(t, rule.Resources, "*", "%s grants every resource", role)
	assert.NotContains(t, rule.Verbs, "*", "%s grants every verb", role)

	if slices.Contains(rule.Resources, "secrets") {
		assert.Equal(t, []string{"cluster-ca"}, rule.ResourceNames, "%s: Secrets by the CA Secret's name only", role)
		assert.Subset(t, []string{"get", "list", "watch"}, rule.Verbs, "%s: reads only", role)
	}

	if slices.Contains(rule.Resources, "configmaps") && len(rule.ResourceNames) == 0 {
		assert.Equal(t, []string{"create"}, rule.Verbs, "%s: ConfigMaps not named only for create", role)
	}

	followed := []string{"gateways", "gatewayclasses", "httproutes", "grpcroutes", "namespaces"}

	if slices.ContainsFunc(rule.Resources, func(res string) bool { return slices.Contains(followed, res) }) {
		for _, w := range []string{"create", "update", "patch", "delete", "deletecollection"} {
			assert.NotContains(t, rule.Verbs, w, "%s writes %v", role, rule.Resources)
		}
	}
}

// allows reports whether one rule of the roles applying in ns grants every verb on resource in group, for the object
// name or, when name is empty, for any object.
func allows(roles []boundRole, ns, group, resource, name string, verbs ...string) bool {
	return slices.ContainsFunc(roles, func(role boundRole) bool {
		return role.namespace == ns && slices.ContainsFunc(role.rules, func(rule rbacv1.PolicyRule) bool {
			named := len(rule.ResourceNames) == 0 && name == "" || slices.Equal(rule.ResourceNames, []string{name})

			return named && slices.Contains(rule.APIGroups, group) && slices.Contains(rule.Resources, resource) &&
				!slices.ContainsFunc(verbs, func(v string) bool { return !slices.Contains(rule.Verbs, v) })
		})
	})
}

func TestDeploymentWiresProbesPortsAndShutdown(t *testing.T) {
	r := render(t, chartDir, nil)
	d, container := r.deployment()

	require.NotEmpty(t, container.Args)
	assert.Equal(t, "run", container.Args[0], "the Deployment runs run")

	ports := map[string]int32{}

	for _, p := range container.Ports {
		ports[p.Name] = p.ContainerPort
	}

	assert.Equal(t, int32(8090), ports["metrics"], "a port 8090 named for metrics")

	for name, probe := range map[string]*corev1.Probe{"liveness": container.LivenessProbe, "readiness": container.ReadinessProbe} {
		require.NotNil(t, probe, name)
		require.NotNil(t, probe.HTTPGet, name)

		port := probe.HTTPGet.Port.IntVal

		if probe.HTTPGet.Port.StrVal != "" {
			port = ports[probe.HTTPGet.Port.StrVal]
		}

		assert.Equal(t, int32(9090), port, "%s probe on the health port", name)
	}

	assert.Equal(t, "/healthz", container.LivenessProbe.HTTPGet.Path)
	assert.Equal(t, "/readyz", container.ReadinessProbe.HTTPGet.Path)

	require.NotNil(t, d.Spec.Template.Spec.TerminationGracePeriodSeconds)
	assert.GreaterOrEqual(t, *d.Spec.Template.Spec.TerminationGracePeriodSeconds, int64(30))

	svc := one[corev1.Service](r, "Service")
	require.Len(t, svc.Spec.Ports, 1)
	assert.Equal(t, "metrics", svc.Spec.Ports[0].Name)
	assert.Equal(t, int32(8090), svc.Spec.Ports[0].Port)
	assert.Equal(t, "metrics", svc.Spec.Ports[0].TargetPort.StrVal)
}

func TestImageTagFollowsTheAppVersion(t *testing.T) {
	t.Run("in the repository", func(t *testing.T) {
		var meta struct {
			AppVersion string `json:"appVersion"`
		}

		b, err := os.ReadFile(filepath.Join(chartDir, "Chart.yaml"))
		require.NoError(t, err)
		require.NoError(t, k8syaml.Unmarshal(b, &meta))
		require.NotEmpty(t, meta.AppVersion)

		_, container := render(t, chartDir, nil).deployment()
		assert.True(t, strings.HasSuffix(container.Image, ":v"+meta.AppVersion), container.Image)
	})

	t.Run("packaged for v0.1.0", func(t *testing.T) {
		dir := t.TempDir()
		helm(t, "package", chartDir, "--version", "0.1.0", "--app-version", "0.1.0", "--destination", dir)

		r := render(t, filepath.Join(dir, "cloudflare-aop-controller-0.1.0.tgz"), nil)
		d, container := r.deployment()

		assert.Equal(t, "ghcr.io/sikhlana/cloudflare-aop-controller:v0.1.0", container.Image)
		assert.Equal(t, "cloudflare-aop-controller-0.1.0", d.Labels["helm.sh/chart"], "chart version")
		assert.Equal(t, "0.1.0", d.Labels["app.kubernetes.io/version"], "app version")
	})
}

// boundRole is a Role or ClusterRole bound to the ServiceAccount, with the namespace it applies in ("" for cluster-wide).
type boundRole struct {
	name      string
	namespace string
	rules     []rbacv1.PolicyRule
}

// bound returns the roles of kind that a binding grants the ServiceAccount in the release's namespace.
func bound(t *testing.T, r rendered, kind, serviceAccount string) []boundRole {
	t.Helper()

	var out []boundRole

	subjectOK := func(subjects []rbacv1.Subject) bool {
		return slices.ContainsFunc(subjects, func(s rbacv1.Subject) bool {
			return s.Kind == "ServiceAccount" && s.Name == serviceAccount && s.Namespace == namespace
		})
	}

	if kind == "ClusterRole" {
		for _, b := range all[rbacv1.ClusterRoleBinding](r, "ClusterRoleBinding") {
			for _, role := range all[rbacv1.ClusterRole](r, "ClusterRole") {
				if b.RoleRef.Kind == kind && b.RoleRef.Name == role.Name && subjectOK(b.Subjects) {
					out = append(out, boundRole{name: role.Name, rules: role.Rules})
				}
			}
		}

		return out
	}

	for _, b := range all[rbacv1.RoleBinding](r, "RoleBinding") {
		for _, role := range all[rbacv1.Role](r, "Role") {
			if b.RoleRef.Kind == kind && b.RoleRef.Name == role.Name && role.Namespace == b.Namespace &&
				subjectOK(b.Subjects) {
				out = append(out, boundRole{name: role.Name, namespace: role.Namespace, rules: role.Rules})
			}
		}
	}

	return out
}

// documentedKeys returns the keys docs/configuration.md's settings table lists.
func documentedKeys(t *testing.T) []string {
	t.Helper()

	f, err := os.Open("../../docs/configuration.md")
	require.NoError(t, err)

	defer f.Close()

	var (
		keys     []string
		settings bool
	)

	sc := bufio.NewScanner(f)

	for sc.Scan() {
		line := sc.Text()

		switch {
		case strings.HasPrefix(line, "## "):
			settings = line == "## Settings"
		case settings && strings.HasPrefix(line, "| "):
			key := strings.TrimSpace(strings.Split(line, "|")[1])

			if key != "Key" && !strings.HasPrefix(key, "-") {
				keys = append(keys, key)
			}
		}
	}

	require.NoError(t, sc.Err())
	require.NotEmpty(t, keys)

	return keys
}

// lookup finds a dotted key in a decoded config file.
func lookup(file map[string]any, key string) (any, bool) {
	var v any = file

	for part := range strings.SplitSeq(key, ".") {
		m, ok := v.(map[string]any)

		if !ok {
			return nil, false
		}

		if v, ok = m[part]; !ok {
			return nil, false
		}
	}

	return v, true
}
