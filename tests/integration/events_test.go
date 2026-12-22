package integration_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx/fxtest"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/controller"
)

// TestOneShotEventsAreNeverStarved records 30 CloudflareError Events on one Gateway, as retries during an outage
// would, then a ZoneFull Event: it still reaches the API, since a different reason or message is never rate-limited
// by the first.
func TestOneShotEventsAreNeverStarved(t *testing.T) {
	c := startCluster(t)

	mgr, err := ctrl.NewManager(c.config, ctrl.Options{
		Scheme:                 testScheme(t),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	require.NoError(t, err)

	lc := fxtest.NewLifecycle(t)
	recorder, err := controller.NewEvents(controller.EventsParams{Lifecycle: lc, Manager: mgr})
	require.NoError(t, err)

	lc.RequireStart()
	defer lc.RequireStop()

	gw := &corev1.ObjectReference{
		APIVersion: gatewayv1.GroupVersion.String(), Kind: "Gateway", Namespace: c.namespace, Name: "eu",
	}

	for range 30 {
		recorder.Eventf(gw, nil, corev1.EventTypeWarning, "CloudflareError", "Link", "a Cloudflare call failed")
	}

	recorder.Eventf(gw, nil, corev1.EventTypeWarning, "ZoneFull", "Mint", "zone example.com holds 10 certificates")

	require.Eventually(t, func() bool {
		return len(events(t, c, "Gateway", "eu", "ZoneFull")) == 1
	}, eventually, poll, "the ZoneFull Event never reached the API")
}

// TestEventsFoundAsKubectlDescribeFindsThem looks a route's Events up as kubectl describe does, by the object's UID:
// the controller's Event on it is found.
func TestEventsFoundAsKubectlDescribeFindsThem(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, "shop.example.net")
	startController(t, sc.stub, sc.eu1())

	var route gatewayv1.HTTPRoute
	require.NoError(t, sc.c.client.Get(t.Context(), types.NamespacedName{Namespace: sc.c.namespace, Name: routeName},
		&route))

	coreClient, err := corev1client.NewForConfig(sc.c.config)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		found, searchErr := coreClient.Events(sc.c.namespace).SearchWithContext(t.Context(), testScheme(t), &route)

		return searchErr == nil && slices.ContainsFunc(found.Items, func(e corev1.Event) bool {
			return e.Reason == "HostnameSkipped"
		})
	}, eventually, poll, "kubectl describe wouldn't show the route's Event")
}
