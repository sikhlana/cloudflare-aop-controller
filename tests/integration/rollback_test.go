package integration_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
	appsv1ac "k8s.io/client-go/applyconfigurations/apps/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	metav1ac "k8s.io/client-go/applyconfigurations/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cleanup"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
)

// TestRollbackNeedsNoForce shows why aborting a failed uninstall rolls back without --force-conflicts: cleanup's scale
// patch takes the replicas out of the field manager that applied them, Helm 4 applying server-side as helm, and records
// no owner, so helm's re-apply of its replica count succeeds without force and restores the count.
func TestRollbackNeedsNoForce(t *testing.T) {
	c := startCluster(t)

	// The chart's Deployment as Helm sends it on every apply: built afresh, since Apply fills in what the server answers.
	manifest := func() *appsv1ac.DeploymentApplyConfiguration {
		labels := map[string]string{"app.kubernetes.io/name": "cloudflare-aop-controller"}

		return appsv1ac.Deployment(deploymentName, c.namespace).WithSpec(appsv1ac.DeploymentSpec().
			WithReplicas(2).
			WithSelector(metav1ac.LabelSelector().WithMatchLabels(labels)).
			WithTemplate(corev1ac.PodTemplateSpec().
				WithLabels(labels).
				WithSpec(corev1ac.PodSpec().WithContainers(corev1ac.Container().
					WithName("controller").WithImage("controller")))))
	}

	require.NoError(t, c.client.Apply(t.Context(), manifest(), client.FieldOwner("helm")))

	mgr, err := ctrl.NewManager(c.config, ctrl.Options{
		Scheme:                 testScheme(t),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	require.NoError(t, err)

	scaler := cleanup.NewScaler(cleanup.ScalerParams{Manager: mgr, Namespace: kube.Namespace(c.namespace)})
	require.NoError(t, scaler.ScaleToZero(t.Context(), deploymentName))
	require.Equal(t, int32(0), replicas(t, c, c.namespace))

	var d appsv1.Deployment
	require.NoError(
		t,
		c.client.Get(t.Context(), types.NamespacedName{Namespace: c.namespace, Name: deploymentName}, &d),
	)

	for _, mf := range d.ManagedFields {
		assert.NotContains(t, mf.FieldsV1.String(), `"f:replicas"`, "%s owns the replicas after the scale patch",
			mf.Manager)
	}

	require.NoError(t, c.client.Apply(t.Context(), manifest(), client.FieldOwner("helm")), "no force needed")
	assert.Equal(t, int32(2), replicas(t, c, c.namespace), "the re-apply restores the count")

	require.NoError(
		t,
		c.client.Get(t.Context(), types.NamespacedName{Namespace: c.namespace, Name: deploymentName}, &d),
	)

	owners := 0

	for _, mf := range d.ManagedFields {
		if strings.Contains(mf.FieldsV1.String(), `"f:replicas"`) {
			owners++

			assert.Equal(t, "helm", mf.Manager)
		}
	}

	assert.Equal(t, 1, owners, "helm owns the replicas again")
}
