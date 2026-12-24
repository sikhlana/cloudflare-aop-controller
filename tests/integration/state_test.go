package integration_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/controller"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves/leavestest"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/zones"
)

// resolveTo resolves every hostname to one managed zone.
type resolveTo cloudflare.Zone

func (r resolveTo) Resolve(string) zones.Resolution {
	return zones.Resolution{Zone: cloudflare.Zone(r), Outcome: zones.Resolved}
}

// TestClusterStateOverTheAPIReader reads the desired hostnames and the bundle through an unstarted manager's API
// reader, as the cleanup command does with no cache started.
func TestClusterStateOverTheAPIReader(t *testing.T) {
	c := startCluster(t)
	ns := newNamespace(t, c)
	ca := leavestest.NewCA(t, "eu-1 a", time.Now().Add(year))
	createPKI(t, c, ns, ca, ca)

	gw := createGateway(t, c, "eu", c.namespace+"-eu")
	createRoute(t, c, []types.NamespacedName{gw}, api)

	mgr, err := ctrl.NewManager(c.config, ctrl.Options{
		Scheme:                 testScheme(t),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	})
	require.NoError(t, err)

	state := controller.NewClusterStateOn(mgr.GetAPIReader(), controller.ClusterStateParams{
		Discovery: discovery.New(discovery.Params{
			Config:   discovery.Config{GatewayClasses: []string{c.namespace + "-eu"}},
			Resolver: resolveTo(cloudflare.Zone{ID: "zone-1", Name: zoneName}),
		}),
		Namespace:   kube.Namespace(ns),
		CASecret:    kube.CASecretConfig{Name: caSecretName},
		TrustBundle: kube.TrustBundleConfig{Name: bundleName, Key: "ca.crt"},
	})

	desired, err := state.Desired(t.Context())
	require.NoError(t, err)
	require.Contains(t, desired.Zones, zoneName)
	require.Len(t, desired.Zones[zoneName].Hostnames, 1)
	assert.Equal(t, api, desired.Zones[zoneName].Hostnames[0].Name)

	bundle, err := state.Bundle(t.Context())
	require.NoError(t, err)
	assert.True(t, bundle.Holds(ca.Parse(t).Certificate))
}
