package integration_test

import (
	"bytes"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves/leavestest"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/links"
)

const (
	caSecretName = "cluster-ca"
	bundleName   = "trusted-siblings"

	// gatewayController is the controller the tests write route status as, standing in for a Gateway implementation.
	gatewayController = "example.com/gateway"

	// pokeAnnotation is changed on a Gateway to enqueue every zone.
	pokeAnnotation = "test.example.com/poke"

	// routeName names the route each scenario serves its hostnames through.
	routeName = "web"

	year = 365 * 24 * time.Hour
)

// newNamespace creates a namespace for one controller's own objects: its CA Secret, bundle, record and lease.
func newNamespace(t *testing.T, c cluster) string {
	t.Helper()

	ns := &corev1.Namespace{GenerateName: "controller-"}
	require.NoError(t, c.client.Create(t.Context(), ns))

	return ns.Name
}

// createPKI creates the CA Secret holding ca and the trust bundle holding bundle in namespace.
func createPKI(t *testing.T, c cluster, namespace string, ca leavestest.CA, bundle ...leavestest.CA) {
	t.Helper()

	require.NoError(t, c.client.Create(t.Context(), &corev1.Secret{
		Name: caSecretName, Namespace: namespace,
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{corev1.TLSCertKey: ca.CertPEM, corev1.TLSPrivateKeyKey: ca.KeyPEM},
	}))

	if len(bundle) > 0 {
		createBundle(t, c, namespace, bundle...)
	}
}

// createBundle creates the trust bundle holding cas in namespace.
func createBundle(t *testing.T, c cluster, namespace string, cas ...leavestest.CA) {
	t.Helper()

	var b bytes.Buffer

	for _, ca := range cas {
		b.Write(ca.CertPEM)
	}

	require.NoError(t, c.client.Create(t.Context(), &corev1.ConfigMap{
		Name: bundleName, Namespace: namespace,
		Data: map[string]string{"ca.crt": b.String()},
	}))
}

// setCA switches the CA Secret in namespace to ca.
func setCA(t *testing.T, c cluster, namespace string, ca leavestest.CA) {
	t.Helper()

	update(t, c, types.NamespacedName{Namespace: namespace, Name: caSecretName}, &corev1.Secret{},
		func(s *corev1.Secret) {
			s.Data = map[string][]byte{corev1.TLSCertKey: ca.CertPEM, corev1.TLSPrivateKeyKey: ca.KeyPEM}
		})
}

// createGateway creates an opted-in Gateway of class with one HTTP listener for any hostname, in the test's namespace.
func createGateway(t *testing.T, c cluster, name, class string) types.NamespacedName {
	t.Helper()

	gw := &gatewayv1.Gateway{
		Name: name, Namespace: c.namespace,
		Annotations: map[string]string{discovery.Annotation: "true"},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(class),
			Listeners:        []gatewayv1.Listener{{Name: "http", Port: 80, Protocol: gatewayv1.HTTPProtocolType}},
		},
	}
	require.NoError(t, c.client.Create(t.Context(), gw))

	return client.ObjectKeyFromObject(gw)
}

// optOut removes a Gateway's opt-in annotation.
func optOut(t *testing.T, c cluster, gw types.NamespacedName) {
	t.Helper()

	update(t, c, gw, &gatewayv1.Gateway{}, func(g *gatewayv1.Gateway) { delete(g.Annotations, discovery.Annotation) })
}

// poke changes an annotation on a Gateway, which enqueues every managed zone in every controller.
func poke(t *testing.T, c cluster, gw types.NamespacedName) {
	t.Helper()

	update(t, c, gw, &gatewayv1.Gateway{}, func(g *gatewayv1.Gateway) {
		n, _ := strconv.Atoi(g.Annotations[pokeAnnotation])
		g.Annotations[pokeAnnotation] = strconv.Itoa(n + 1)
	})
}

// createRoute creates the scenario's HTTPRoute serving hostnames through gateways, and writes its status as accepted by
// each, as a Gateway implementation would.
func createRoute(t *testing.T, c cluster, gateways []types.NamespacedName, hostnames ...string) {
	t.Helper()

	route := &gatewayv1.HTTPRoute{Name: routeName, Namespace: c.namespace}

	for _, gw := range gateways {
		route.Spec.ParentRefs = append(route.Spec.ParentRefs, gatewayv1.ParentReference{
			Name: gatewayv1.ObjectName(gw.Name),
		})
	}

	for _, h := range hostnames {
		route.Spec.Hostnames = append(route.Spec.Hostnames, gatewayv1.Hostname(h))
	}

	require.NoError(t, c.client.Create(t.Context(), route))

	for _, ref := range route.Spec.ParentRefs {
		route.Status.Parents = append(route.Status.Parents, gatewayv1.RouteParentStatus{
			ParentRef:      ref,
			ControllerName: gatewayController,
			Conditions: []metav1.Condition{{
				Type:               string(gatewayv1.RouteConditionAccepted),
				Status:             metav1.ConditionTrue,
				Reason:             string(gatewayv1.RouteReasonAccepted),
				Message:            "accepted",
				LastTransitionTime: metav1.Now(),
			}},
		})
	}

	require.NoError(t, c.client.Status().Update(t.Context(), route))
}

// setHostnames changes the hostnames the scenario's route serves.
func setHostnames(t *testing.T, c cluster, hostnames ...string) {
	t.Helper()

	update(t, c, types.NamespacedName{Namespace: c.namespace, Name: routeName}, &gatewayv1.HTTPRoute{},
		func(r *gatewayv1.HTTPRoute) {
			r.Spec.Hostnames = nil

			for _, h := range hostnames {
				r.Spec.Hostnames = append(r.Spec.Hostnames, gatewayv1.Hostname(h))
			}
		})
}

// deleteRoute deletes the scenario's route.
func deleteRoute(t *testing.T, c cluster) {
	t.Helper()

	require.NoError(t, c.client.Delete(t.Context(), &gatewayv1.HTTPRoute{Name: routeName, Namespace: c.namespace}))
}

// update applies change to the object at key, retrying on conflict.
func update[T client.Object](t *testing.T, c cluster, key types.NamespacedName, obj T, change func(T)) {
	t.Helper()

	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := c.client.Get(t.Context(), key, obj); err != nil {
			return err
		}

		change(obj)

		return c.client.Update(t.Context(), obj)
	}))
}

// events returns the Events with reason about the object of kind and name in the test's namespace.
func events(t *testing.T, c cluster, kind, name, reason string) []eventsv1.Event {
	t.Helper()

	var list eventsv1.EventList
	require.NoError(t, c.client.List(t.Context(), &list, client.InNamespace(c.namespace)))

	var out []eventsv1.Event

	for _, e := range list.Items {
		if e.Regarding.Kind == kind && e.Regarding.Name == name && e.Reason == reason {
			out = append(out, e)
		}
	}

	return out
}

// notes returns each Event's message.
func notes(es []eventsv1.Event) []string {
	out := make([]string, 0, len(es))

	for _, e := range es {
		out = append(out, e.Note)
	}

	return out
}

// recordedHostnames reads a controller's record of the scenario's zone.
func recordedHostnames(t *testing.T, c cluster, namespace string) []string {
	t.Helper()

	var cm corev1.ConfigMap

	err := c.client.Get(t.Context(), client.ObjectKey{Namespace: namespace, Name: links.DefaultRecordName}, &cm)

	if client.IgnoreNotFound(err) == nil && err != nil {
		return nil
	}

	require.NoError(t, err)

	return strings.Fields(cm.Data[zoneName])
}

// controllerUnderTest is one running controller: the leader replica of a cluster, with its config, clock and metrics.
type controllerUnderTest struct {
	*replica

	config controllerConfig
	clock  *testClock
	reader *sdkmetric.ManualReader
}

// startController starts a replica of the controller cfg describes, against s, and waits for it to lead.
func startController(t *testing.T, s *stub, cfg controllerConfig) *controllerUnderTest {
	t.Helper()

	ctrl := &controllerUnderTest{config: cfg, clock: &testClock{}, reader: sdkmetric.NewManualReader()}
	ctrl.replica = startReplica(t, writeConfig(t, cfg), withStub(s), withClock(ctrl.clock), withReader(ctrl.reader))
	ctrl.release()

	require.Eventually(t, ctrl.elected, eventually, 20*time.Millisecond, "%s never led", cfg.cluster)

	return ctrl
}

// reconciles returns how many reconciles of the scenario's zone the controller has finished.
func (ctrl *controllerUnderTest) reconciles(t *testing.T) uint64 {
	t.Helper()

	var n uint64

	for _, m := range ctrl.collect(t) {
		if h, ok := m.Data.(metricdata.Histogram[float64]); ok && m.Name == "cloudflare_aop.reconcile.duration" {
			for _, dp := range h.DataPoints {
				if v, _ := dp.Attributes.Value("zone"); v.AsString() == zoneName {
					n += dp.Count
				}
			}
		}
	}

	return n
}

// gauge returns an int gauge's value for the scenario's zone, and whether it has one.
func (ctrl *controllerUnderTest) gauge(t *testing.T, name string) (int64, bool) {
	t.Helper()

	for _, m := range ctrl.collect(t) {
		if g, ok := m.Data.(metricdata.Gauge[int64]); ok && m.Name == name {
			for _, dp := range g.DataPoints {
				if v, _ := dp.Attributes.Value("zone"); v.AsString() == zoneName {
					return dp.Value, true
				}
			}
		}
	}

	return 0, false
}

func (ctrl *controllerUnderTest) collect(t *testing.T) []metricdata.Metrics {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(t, ctrl.reader.Collect(t.Context(), &rm))

	var out []metricdata.Metrics

	for _, sm := range rm.ScopeMetrics {
		out = append(out, sm.Metrics...)
	}

	return out
}

// reconcileAfter enqueues every zone by poking gw and waits for the controller to finish reconciling the scenario's zone
// again.
func (ctrl *controllerUnderTest) reconcileAfter(t *testing.T, c cluster, gw types.NamespacedName) {
	t.Helper()

	n := ctrl.reconciles(t)
	poke(t, c, gw)

	require.Eventually(t, func() bool { return ctrl.reconciles(t) > n }, eventually, 20*time.Millisecond,
		"%s didn't reconcile the zone", ctrl.config.cluster)
}

// sees waits for the controller's cache to hold obj as check wants it, so its next reconcile acts on it.
func (ctrl *controllerUnderTest) sees(t *testing.T, key types.NamespacedName, obj client.Object, check func() bool) {
	t.Helper()

	require.Eventually(t, func() bool {
		return ctrl.manager.GetClient().Get(t.Context(), key, obj) == nil && check()
	}, eventually, 20*time.Millisecond, "the controller's cache never caught up")
}
