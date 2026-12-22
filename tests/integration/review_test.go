package integration_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
)

// TestSkippedHostnamesReportedWithNoManagedZone runs eu-1 with an allowlist holding no zone the token lists, so no zone
// is managed: the route serving a hostname no zone owns and one whose zone isn't allowed still gets an Event for each,
// with its own message.
func TestSkippedHostnamesReportedWithNoManagedZone(t *testing.T) {
	sc := newScenario(t, 0)
	sc.stub.addZone("example.org")
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, "shop.example.net", "api.example.org")

	cfg := sc.eu1()
	cfg.zones = []string{"example.net"}
	startController(t, sc.stub, cfg)

	require.Eventually(t, func() bool {
		return len(events(t, sc.c, "HTTPRoute", routeName, "HostnameSkipped")) == 2
	}, eventually, poll, "the route never got an Event per hostname")

	assert.ElementsMatch(t, []string{
		"hostname shop.example.net can't be linked: no Cloudflare zone the token lists owns it",
		"hostname api.example.org can't be linked: its zone example.org isn't in the zone allowlist",
	}, notes(events(t, sc.c, "HTTPRoute", routeName, "HostnameSkipped")), "each with its own message")
	assert.Empty(t, sc.stub.writes(""), "nothing written")
}

// TestFullZonesReportedPerZone needs a leaf in two zones, each holding ten sibling certificates, for hostnames one
// Gateway serves: the Gateway gets an Event per zone, each naming its zone.
func TestFullZonesReportedPerZone(t *testing.T) {
	sc := newScenario(t, 0)
	org := sc.stub.addZone("example.org")
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA, sc.usCA)

	for _, zone := range []string{sc.zone, org} {
		for range 10 {
			sc.stub.addCertificate(zone, sc.usCA.Leaf(t, "us-1", time.Now().Add(25*24*time.Hour)))
		}
	}

	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api, "api.example.org")
	startController(t, sc.stub, sc.eu1())

	require.Eventually(t, func() bool {
		return len(events(t, sc.c, "Gateway", sc.gateway.Name, "ZoneFull")) == 2
	}, eventually, poll, "the Gateway never got an Event per full zone")

	got := notes(events(t, sc.c, "Gateway", sc.gateway.Name, "ZoneFull"))
	assert.True(
		t,
		slices.ContainsFunc(got, func(n string) bool { return strings.Contains(n, "zone example.com ") }),
		got,
	)
	assert.True(
		t,
		slices.ContainsFunc(got, func(n string) bool { return strings.Contains(n, "zone example.org ") }),
		got,
	)
	assert.Empty(t, sc.stub.writes("eu-1"))
}

// TestOnlyTheLeaderWrites runs a standby beside the leader, both of eu-1 with tokens told apart: only the leader writes
// to Cloudflare; once its lease is taken from it, neither writes.
func TestOnlyTheLeaderWrites(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api)

	leader := startController(t, sc.stub, sc.eu1())
	sc.waitLinked(t, "eu-1", api)

	standbyCfg := sc.eu1()
	standbyCfg.tokenName = "eu-1-standby"
	standby := startReplica(t, writeConfig(t, standbyCfg), withStub(sc.stub))
	standby.release()

	setHostnames(t, sc.c, api, www)
	sc.waitLinked(t, "eu-1", api, www)
	assert.False(t, standby.elected(), "the standby never led")
	assert.Empty(t, sc.stub.writes("eu-1-standby"), "the standby made no Cloudflare write")

	var taken coordinationv1.Lease

	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		key := client.ObjectKey{Namespace: sc.eu, Name: kube.DefaultLeaderElectionID}

		if err := sc.c.client.Get(t.Context(), key, &taken); err != nil {
			return err
		}

		now := metav1.NowMicro()
		taken.Spec.HolderIdentity = new("intruder")
		taken.Spec.AcquireTime, taken.Spec.RenewTime = &now, &now
		taken.Spec.LeaseDurationSeconds = new(int32(3600))

		return sc.c.client.Update(t.Context(), &taken)
	}))
	require.ErrorContains(t, leader.wait(t), "leader election lost")

	writes := len(sc.stub.writes(""))
	setHostnames(t, sc.c, api, www, "new.example.com")

	// Watched for several lease retry periods, in which a replica still writing would claim the new hostname.
	tick := time.NewTicker(fastLease.RetryPeriod)
	defer tick.Stop()

	for deadline := time.Now().Add(5 * fastLease.RetryPeriod); time.Now().Before(deadline); <-tick.C {
		require.Len(t, sc.stub.writes(""), writes, "a replica without the lease wrote to Cloudflare")
	}

	assert.False(t, standby.elected(), "the intruder holds the lease")
}

// TestRouteAcceptedLater links a route's hostnames once its Gateway accepts it, without a restart.
func TestRouteAcceptedLater(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)

	route := &gatewayv1.HTTPRoute{Name: routeName, Namespace: sc.c.namespace}
	route.Spec.ParentRefs = []gatewayv1.ParentReference{{Name: gatewayv1.ObjectName(sc.gateway.Name)}}
	route.Spec.Hostnames = []gatewayv1.Hostname{api}
	require.NoError(t, sc.c.client.Create(t.Context(), route))
	setAccepted(t, sc, route, metav1.ConditionFalse)

	eu1 := startController(t, sc.stub, sc.eu1())
	require.Eventually(t, func() bool { return eu1.reconciles(t) > 0 }, eventually, poll)
	eu1.reconcileAfter(t, sc.c, sc.gateway)
	assert.Empty(t, sc.stub.linked(sc.zone), "nothing linked while the route isn't accepted")

	setAccepted(t, sc, route, metav1.ConditionTrue)
	sc.waitLinked(t, "eu-1", api)
}

// TestRouteDeleted voids the hostname of the only route serving it once the route is deleted and the adopted re-check
// interval has passed, without a restart.
func TestRouteDeleted(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)
	createRoute(t, sc.c, []types.NamespacedName{sc.gateway}, api)

	eu1 := startController(t, sc.stub, sc.eu1())
	sc.waitLinked(t, "eu-1", api)

	deleteRoute(t, sc.c)
	require.Eventually(t, func() bool {
		err := eu1.manager.GetClient().Get(t.Context(),
			types.NamespacedName{Namespace: sc.c.namespace, Name: routeName}, &gatewayv1.HTTPRoute{})

		return apierrors.IsNotFound(err)
	}, eventually, poll, "the controller's cache never saw the route deleted")
	eu1.reconcileAfter(t, sc.c, sc.gateway)
	eu1.clock.advance(eu1.config.recheckOrDefault())
	eu1.reconcileAfter(t, sc.c, sc.gateway)

	sc.waitUnlinked(t, api)
}

// TestNamespaceLabelRemoved serves a hostname through a listener that selects route namespaces by label: it's linked
// while the route's namespace carries the label, and voided once the label is removed and the interval has passed.
func TestNamespaceLabelRemoved(t *testing.T) {
	sc := newScenario(t, 0)
	createPKI(t, sc.c, sc.eu, sc.euCA, sc.euCA)

	team := &corev1.Namespace{GenerateName: "team-", Labels: map[string]string{"tier": "public"}}
	require.NoError(t, sc.c.client.Create(t.Context(), team))

	gw := &gatewayv1.Gateway{
		Name: "selective", Namespace: sc.c.namespace,
		Annotations: map[string]string{discovery.Annotation: "true"},
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: gatewayv1.ObjectName(sc.class("eu")),
			Listeners: []gatewayv1.Listener{{
				Name: "http", Port: 80, Protocol: gatewayv1.HTTPProtocolType,
				AllowedRoutes: &gatewayv1.AllowedRoutes{Namespaces: &gatewayv1.RouteNamespaces{
					From:     new(gatewayv1.NamespacesFromSelector),
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "public"}},
				}},
			}},
		},
	}
	require.NoError(t, sc.c.client.Create(t.Context(), gw))

	route := &gatewayv1.HTTPRoute{Name: routeName, Namespace: team.Name}
	route.Spec.ParentRefs = []gatewayv1.ParentReference{{
		Name: gatewayv1.ObjectName(gw.Name), Namespace: new(gatewayv1.Namespace(sc.c.namespace)),
	}}
	route.Spec.Hostnames = []gatewayv1.Hostname{api}
	require.NoError(t, sc.c.client.Create(t.Context(), route))
	setAccepted(t, sc, route, metav1.ConditionTrue)

	eu1 := startController(t, sc.stub, sc.eu1())
	sc.waitLinked(t, "eu-1", api)

	update(t, sc.c, client.ObjectKeyFromObject(team), &corev1.Namespace{}, func(ns *corev1.Namespace) {
		delete(ns.Labels, "tier")
	})

	var seen corev1.Namespace
	eu1.sees(t, client.ObjectKeyFromObject(team), &seen, func() bool { return seen.Labels["tier"] == "" })
	eu1.reconcileAfter(t, sc.c, sc.gateway)
	eu1.clock.advance(eu1.config.recheckOrDefault())
	eu1.reconcileAfter(t, sc.c, sc.gateway)

	sc.waitUnlinked(t, api)
}

// setAccepted writes the route's status as its every parent reporting Accepted with status, as a Gateway implementation
// would.
func setAccepted(t *testing.T, sc *scenario, route *gatewayv1.HTTPRoute, status metav1.ConditionStatus) {
	t.Helper()

	require.NoError(t, retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var r gatewayv1.HTTPRoute

		if err := sc.c.client.Get(t.Context(), client.ObjectKeyFromObject(route), &r); err != nil {
			return err
		}

		r.Status.Parents = nil

		for _, ref := range r.Spec.ParentRefs {
			r.Status.Parents = append(r.Status.Parents, gatewayv1.RouteParentStatus{
				ParentRef:      ref,
				ControllerName: gatewayController,
				Conditions: []metav1.Condition{{
					Type:               string(gatewayv1.RouteConditionAccepted),
					Status:             status,
					Reason:             string(gatewayv1.RouteReasonAccepted),
					Message:            "accepted",
					LastTransitionTime: metav1.Now(),
				}},
			})
		}

		return sc.c.client.Status().Update(t.Context(), &r)
	}))
}
