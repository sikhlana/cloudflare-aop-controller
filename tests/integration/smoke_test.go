package integration_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// TestEnvtestServesGatewayAPI shows the harness runs Gateway API's standard CRDs: a Gateway and an HTTPRoute attached
// to it are created and read back.
func TestEnvtestServesGatewayAPI(t *testing.T) {
	c := startCluster(t)

	gateway := &gatewayv1.Gateway{
		Name: "public", Namespace: c.namespace,
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: "public",
			Listeners: []gatewayv1.Listener{{
				Name:     "https",
				Hostname: new(gatewayv1.Hostname("*.example.com")),
				Port:     443,
				Protocol: gatewayv1.HTTPSProtocolType,
			}},
		},
	}
	require.NoError(t, c.client.Create(t.Context(), gateway))

	route := &gatewayv1.HTTPRoute{
		Name: "api", Namespace: c.namespace,
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{{Name: "public"}},
			},
			Hostnames: []gatewayv1.Hostname{"api.example.com"},
		},
	}
	require.NoError(t, c.client.Create(t.Context(), route))

	var got gatewayv1.HTTPRoute
	require.NoError(t, c.client.Get(t.Context(), client.ObjectKeyFromObject(route), &got))
	assert.Equal(t, []gatewayv1.Hostname{"api.example.com"}, got.Spec.Hostnames)
	assert.Equal(t, gatewayv1.ObjectName("public"), got.Spec.ParentRefs[0].Name)
}
