package chart_test

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/config/configtest"
)

// job returns the uninstall hook Job and its container.
func (r rendered) job() (batchv1.Job, corev1.Container) {
	r.t.Helper()

	j := one[batchv1.Job](r, "Job")
	require.Len(r.t, j.Spec.Template.Spec.Containers, 1)

	return j, j.Spec.Template.Spec.Containers[0]
}

// env returns the container's environment variable, and whether it has it.
func env(c corev1.Container, name string) (corev1.EnvVar, bool) {
	i := slices.IndexFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == name })

	if i < 0 {
		return corev1.EnvVar{}, false
	}

	return c.Env[i], true
}

// writeValues writes a values file holding content and returns its path.
func writeValues(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "values.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}

// TestUninstallHookRendered renders the pre-delete Job that runs cleanup with the Deployment's ServiceAccount, config
// and token mounts, naming the release's Deployment to stop, never retried, kept for a day after it finishes, deleted
// once it succeeds and printing its logs when it fails.
func TestUninstallHookRendered(t *testing.T) {
	r := render(t, chartDir, nil)
	d, controller := r.deployment()
	j, c := r.job()

	assert.Equal(t, d.Name+"-cleanup", j.Name)
	assert.Equal(t, namespace, j.Namespace)
	assert.Equal(t, map[string]string{
		"helm.sh/hook":                   "pre-delete",
		"helm.sh/hook-weight":            "0",
		"helm.sh/hook-delete-policy":     "before-hook-creation,hook-succeeded",
		"helm.sh/hook-output-log-policy": "hook-failed",
	}, j.Annotations)

	require.NotNil(t, j.Spec.BackoffLimit)
	assert.Equal(t, int32(0), *j.Spec.BackoffLimit, "its pod isn't retried after a failure")
	require.NotNil(t, j.Spec.TTLSecondsAfterFinished)
	assert.Equal(t, int32(86400), *j.Spec.TTLSecondsAfterFinished)
	assert.Equal(t, corev1.RestartPolicyNever, j.Spec.Template.Spec.RestartPolicy)

	assert.Equal(t, append([]string{"cleanup"}, controller.Args[1:]...), c.Args, "cleanup with the controller's config")
	assert.Equal(t, d.Spec.Template.Spec.ServiceAccountName, j.Spec.Template.Spec.ServiceAccountName)
	assert.Equal(t, d.Spec.Template.Spec.Volumes, j.Spec.Template.Spec.Volumes, "the config and token volumes")
	assert.Equal(t, controller.VolumeMounts, c.VolumeMounts)

	deployment, ok := env(c, configtest.EnvPrefix+"CLEANUP_DEPLOYMENT")
	require.True(t, ok)
	assert.Equal(t, d.Name, deployment.Value, "the release's Deployment is the one to stop")

	cm := r.configMap()
	assert.NotContains(t, cm.Data[configKey], "cleanup", "the cleanup settings never reach the shared config file")
}

// TestUninstallHookSharesThePodFields sets every pod field the Deployment and the Job share away from its default, and
// checks the Job's matches the Deployment's.
func TestUninstallHookSharesThePodFields(t *testing.T) {
	r := render(t, chartDir, nil, writeValues(t, `image:
  repository: registry.example.com/aop
  tag: v9.9.9
  pullPolicy: Always
imagePullSecrets: [{name: registry}]
priorityClassName: system-cluster-critical
nodeSelector: {pool: system}
tolerations: [{key: dedicated, operator: Exists, effect: NoSchedule}]
resources: {requests: {cpu: 10m, memory: 32Mi}, limits: {memory: 128Mi}}
podSecurityContext: {runAsNonRoot: true, runAsUser: 65532}
securityContext: {readOnlyRootFilesystem: true, allowPrivilegeEscalation: false}
`))
	d, controller := r.deployment()
	j, c := r.job()
	dp, jp := d.Spec.Template.Spec, j.Spec.Template.Spec

	assert.Equal(t, "registry.example.com/aop:v9.9.9", c.Image)
	assert.Equal(t, controller.Image, c.Image)
	assert.Equal(t, controller.ImagePullPolicy, c.ImagePullPolicy)
	assert.Equal(t, controller.Resources, c.Resources)
	assert.Equal(t, controller.SecurityContext, c.SecurityContext)
	assert.Equal(t, controller.VolumeMounts, c.VolumeMounts)
	assert.Equal(t, dp.ServiceAccountName, jp.ServiceAccountName)
	assert.Equal(t, dp.SecurityContext, jp.SecurityContext)
	assert.Equal(t, dp.ImagePullSecrets, jp.ImagePullSecrets)
	assert.Equal(t, dp.PriorityClassName, jp.PriorityClassName)
	assert.Equal(t, dp.NodeSelector, jp.NodeSelector)
	assert.Equal(t, dp.Tolerations, jp.Tolerations)
	assert.Equal(t, dp.Volumes, jp.Volumes)

	namespaceEnv := configtest.EnvPrefix + "KUBERNETES_NAMESPACE"
	fromController, ok := env(controller, namespaceEnv)
	require.True(t, ok)

	fromJob, ok := env(c, namespaceEnv)
	require.True(t, ok)
	assert.Equal(t, fromController, fromJob, "the namespace from the downward API")
}

// TestUninstallHookPodStaysApart gives the Deployment a required pod anti-affinity and scrape annotations: the Job's pod
// carries neither, and no selector of the Deployment's or the metrics Service's matches it.
func TestUninstallHookPodStaysApart(t *testing.T) {
	r := render(t, chartDir, nil, writeValues(t, `affinity:
  podAntiAffinity:
    requiredDuringSchedulingIgnoredDuringExecution:
      - topologyKey: kubernetes.io/hostname
        labelSelector:
          matchLabels: {app.kubernetes.io/name: cloudflare-aop-controller}
podAnnotations: {prometheus.io/scrape: "true"}
podLabels: {team: edge}
`))
	d, _ := r.deployment()
	j, _ := r.job()
	pod := j.Spec.Template

	require.NotNil(t, d.Spec.Template.Spec.Affinity, "the Deployment keeps its affinity")
	assert.Nil(t, pod.Spec.Affinity)
	assert.Empty(t, pod.Annotations)
	assert.NotContains(t, pod.Labels, "team", "nor the Deployment's pod labels")
	assert.Equal(t, "cleanup", pod.Labels["app.kubernetes.io/component"])

	podLabels := labels.Set(pod.Labels)
	assert.False(t, labels.SelectorFromSet(d.Spec.Selector.MatchLabels).Matches(podLabels), "the Deployment's selector")

	svc := one[corev1.Service](r, "Service")
	assert.False(t, labels.SelectorFromSet(svc.Spec.Selector).Matches(podLabels), "the metrics Service's selector")
}

func TestUninstallHookTurnedOff(t *testing.T) {
	r := render(t, chartDir, []string{"cleanup.onUninstall=false"})

	assert.Empty(t, all[batchv1.Job](r, "Job"))
}

// TestUninstallHookWithLeaderElectionOff sets the cleanup's stop wait to the Deployment's termination grace period, so
// it takes the lease only once the controller's pod has had time to stop.
func TestUninstallHookWithLeaderElectionOff(t *testing.T) {
	for _, grace := range []string{"", "45"} {
		t.Run("grace "+grace, func(t *testing.T) {
			sets := []string{"leaderElection.enabled=false", "replicaCount=1"}

			if grace != "" {
				sets = append(sets, "terminationGracePeriodSeconds="+grace)
			}

			r := render(t, chartDir, sets)
			d, _ := r.deployment()
			_, c := r.job()

			stopWait, ok := env(c, configtest.EnvPrefix+"CLEANUP_STOP_WAIT")
			require.True(t, ok)
			require.NotNil(t, d.Spec.Template.Spec.TerminationGracePeriodSeconds)
			assert.Equal(t, strconv.FormatInt(*d.Spec.Template.Spec.TerminationGracePeriodSeconds, 10)+"s",
				stopWait.Value)
		})
	}
}

// TestUninstallHookNameFits keeps the Job's name within 63 characters for the longest release name Helm takes, 53,
// whose fullname the chart truncates at 63.
func TestUninstallHookNameFits(t *testing.T) {
	name := strings.Repeat("a", 53)

	j, _ := renderRelease(t, name, chartDir, nil).job()

	assert.LessOrEqual(t, len(j.Name), 63, j.Name)
	assert.True(t, strings.HasSuffix(j.Name, "-cleanup"), j.Name)
}
