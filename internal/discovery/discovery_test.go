package discovery_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/zones"
)

var (
	exampleCom   = cloudflare.Zone{ID: "zone-com", Name: "example.com"}
	euExampleCom = cloudflare.Zone{ID: "zone-eu", Name: "eu.example.com"}
)

// resolve resolves as zones.Zones would with example.com and eu.example.com listed and only example.com allowed.
func resolve(hostname string) zones.Resolution {
	switch {
	case hostname == "eu.example.com" || strings.HasSuffix(hostname, ".eu.example.com"):
		return zones.Resolution{Zone: euExampleCom, Outcome: zones.NotAllowed}
	case hostname == "example.com" || strings.HasSuffix(hostname, ".example.com"):
		return zones.Resolution{Zone: exampleCom, Outcome: zones.Resolved}
	default:
		return zones.Resolution{Outcome: zones.NoZone}
	}
}

// Builders for the objects discovery reads.

type listenerOpt func(*gatewayv1.Listener)

func listener(name, hostname string, opts ...listenerOpt) gatewayv1.Listener {
	l := gatewayv1.Listener{Name: gatewayv1.SectionName(name), Port: 443, Protocol: gatewayv1.HTTPSProtocolType}

	if hostname != "" {
		l.Hostname = new(gatewayv1.Hostname(hostname))
	}

	for _, o := range opts {
		o(&l)
	}

	return l
}

func fromNamespaces(from gatewayv1.FromNamespaces, selector *metav1.LabelSelector) listenerOpt {
	return func(l *gatewayv1.Listener) {
		l.AllowedRoutes = &gatewayv1.AllowedRoutes{
			Namespaces: &gatewayv1.RouteNamespaces{From: new(from), Selector: selector},
		}
	}
}

func kinds(ks ...gatewayv1.Kind) listenerOpt {
	return func(l *gatewayv1.Listener) {
		if l.AllowedRoutes == nil {
			l.AllowedRoutes = &gatewayv1.AllowedRoutes{
				Namespaces: &gatewayv1.RouteNamespaces{From: new(gatewayv1.NamespacesFromAll)},
			}
		}

		for _, k := range ks {
			l.AllowedRoutes.Kinds = append(l.AllowedRoutes.Kinds, gatewayv1.RouteGroupKind{Kind: k})
		}
	}
}

func onPort(port gatewayv1.PortNumber, protocol gatewayv1.ProtocolType) listenerOpt {
	return func(l *gatewayv1.Listener) {
		l.Port = port
		l.Protocol = protocol
	}
}

// gateway returns a Gateway in namespace infra of class public, opted in unless annotations say otherwise.
func gateway(name string, annotations map[string]string, listeners ...gatewayv1.Listener) gatewayv1.Gateway {
	if annotations == nil {
		annotations = map[string]string{discovery.Annotation: "true"}
	}

	return gatewayv1.Gateway{
		Namespace:   "infra",
		Name:        name,
		Annotations: annotations,
		Spec: gatewayv1.GatewaySpec{
			GatewayClassName: "public",
			Listeners:        listeners,
		},
	}
}

// parent is a route's reference to a Gateway in infra, with the status the Gateway implementation wrote for it.
type parent struct {
	ref      gatewayv1.ParentReference
	accepted *bool
	inSpec   bool
}

func to(gw string) parent {
	return parent{
		ref: gatewayv1.ParentReference{
			Namespace: new(gatewayv1.Namespace("infra")),
			Name:      gatewayv1.ObjectName(gw),
		},
		accepted: new(true),
		inSpec:   true,
	}
}

func (p parent) section(name string) parent {
	p.ref.SectionName = new(gatewayv1.SectionName(name))

	return p
}

func (p parent) port(port gatewayv1.PortNumber) parent {
	p.ref.Port = new(port)

	return p
}

func (p parent) notAccepted() parent {
	p.accepted = new(false)

	return p
}

func (p parent) noStatus() parent {
	p.accepted = nil

	return p
}

func (p parent) staleStatus() parent {
	p.inSpec = false

	return p
}

func (p parent) listenerSet() parent {
	p.ref.Kind = new(gatewayv1.Kind("ListenerSet"))

	return p
}

func routeStatus(parents []parent) ([]gatewayv1.ParentReference, gatewayv1.RouteStatus) {
	var (
		refs   []gatewayv1.ParentReference
		status gatewayv1.RouteStatus
	)

	for _, p := range parents {
		if p.inSpec {
			refs = append(refs, p.ref)
		}

		if p.accepted == nil {
			continue
		}

		condition := metav1.ConditionFalse

		if *p.accepted {
			condition = metav1.ConditionTrue
		}

		status.Parents = append(status.Parents, gatewayv1.RouteParentStatus{
			ParentRef:      p.ref,
			ControllerName: "example.com/gateway-controller",
			Conditions:     []metav1.Condition{{Type: string(gatewayv1.RouteConditionAccepted), Status: condition}},
		})
	}

	return refs, status
}

func httpRoute(namespace, name string, hostnames []string, parents ...parent) gatewayv1.HTTPRoute {
	refs, status := routeStatus(parents)

	var hs []gatewayv1.Hostname

	for _, h := range hostnames {
		hs = append(hs, gatewayv1.Hostname(h))
	}

	return gatewayv1.HTTPRoute{
		Namespace: namespace,
		Name:      name,
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: refs},
			Hostnames:       hs,
		},
		Status: gatewayv1.HTTPRouteStatus{RouteStatus: status},
	}
}

// grpcRoute returns a GRPCRoute in namespace team-a.
func grpcRoute(name string, hostnames []string, parents ...parent) gatewayv1.GRPCRoute {
	r := httpRoute("team-a", name, hostnames, parents...)

	return gatewayv1.GRPCRoute{
		Namespace: "team-a",
		Name:      name,
		Spec: gatewayv1.GRPCRouteSpec{
			CommonRouteSpec: r.Spec.CommonRouteSpec,
			Hostnames:       r.Spec.Hostnames,
		},
		Status: gatewayv1.GRPCRouteStatus{RouteStatus: r.Status.RouteStatus},
	}
}

func namespace(name string, labels map[string]string) corev1.Namespace {
	return corev1.Namespace{Name: name, Labels: labels}
}

func httpRef(namespace, name string) discovery.RouteRef {
	return discovery.RouteRef{Kind: discovery.KindHTTPRoute, Namespace: namespace, Name: name}
}

// desired flattens a result's desired hostnames into zone name to hostnames.
func desired(r discovery.Result) map[string][]string {
	out := map[string][]string{}

	for name, z := range r.Zones {
		for _, h := range z.Hostnames {
			out[name] = append(out[name], h.Name)
		}
	}

	return out
}

var allNamespaces = fromNamespaces(gatewayv1.NamespacesFromAll, nil)

func TestDesired(t *testing.T) {
	tierPublic := &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "public"}}

	tests := []struct {
		name           string
		gatewayClasses []string
		input          discovery.Input
		want           map[string][]string
		wantSkipped    []discovery.Skipped
	}{
		{
			name: "annotated gateway with an accepted route",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{gateway("public", nil, listener("https", "", allNamespaces))},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", []string{"api.example.com"}, to("public")),
				},
			},
			want: map[string][]string{"example.com": {"api.example.com"}},
		},
		{
			name: "gateway without the annotation",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{
					gateway("public", map[string]string{}, listener("https", "", allNamespaces)),
				},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", []string{"api.example.com"}, to("public")),
				},
			},
			want: map[string][]string{},
		},
		{
			name: "annotation with another value",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{gateway("public", map[string]string{discovery.Annotation: "yes"},
					listener("https", "", allNamespaces))},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", []string{"api.example.com"}, to("public")),
				},
			},
			want: map[string][]string{},
		},
		{
			name:           "gateway class outside the filter",
			gatewayClasses: []string{"internal"},
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{gateway("public", nil, listener("https", "", allNamespaces))},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", []string{"api.example.com"}, to("public")),
				},
			},
			want: map[string][]string{},
		},
		{
			name:           "gateway class in the filter",
			gatewayClasses: []string{"public"},
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{gateway("public", nil, listener("https", "", allNamespaces))},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", []string{"api.example.com"}, to("public")),
				},
			},
			want: map[string][]string{"example.com": {"api.example.com"}},
		},
		{
			name: "route not accepted",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{gateway("public", nil, listener("https", "", allNamespaces))},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", []string{"api.example.com"}, to("public").notAccepted()),
				},
				GRPCRoutes: []gatewayv1.GRPCRoute{
					grpcRoute("rpc", []string{"rpc.example.com"}, to("public").noStatus()),
				},
			},
			want: map[string][]string{},
		},
		{
			name: "accepted grpc route",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{gateway("public", nil, listener("https", "", allNamespaces))},
				GRPCRoutes: []gatewayv1.GRPCRoute{
					grpcRoute("rpc", []string{"rpc.example.com"}, to("public")),
				},
			},
			want: map[string][]string{"example.com": {"rpc.example.com"}},
		},
		{
			name: "status for a parent the route no longer references",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{gateway("public", nil, listener("https", "", allNamespaces))},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", []string{"api.example.com"}, to("public").staleStatus()),
				},
			},
			want: map[string][]string{},
		},
		{
			name: "route hostname under a wildcard listener",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{
					gateway("public", nil, listener("https", "*.example.com", allNamespaces)),
				},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", []string{"api.example.com"}, to("public")),
				},
			},
			want: map[string][]string{"example.com": {"api.example.com"}},
		},
		{
			name: "route hostname outside the listener's",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{
					gateway("public", nil, listener("https", "*.example.org", allNamespaces)),
				},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", []string{"api.example.com"}, to("public")),
				},
			},
			want: map[string][]string{},
		},
		{
			name: "route wildcard under an exact listener",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{
					gateway("public", nil, listener("https", "www.example.com", allNamespaces)),
				},
				HTTPRoutes: []gatewayv1.HTTPRoute{httpRoute("team-a", "www", []string{"*.example.com"}, to("public"))},
			},
			want: map[string][]string{"example.com": {"www.example.com"}},
		},
		{
			name: "route without hostnames inherits the listener's",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{
					gateway("public", nil, listener("https", "eu-1.example.com", allNamespaces)),
				},
				HTTPRoutes: []gatewayv1.HTTPRoute{httpRoute("team-a", "site", nil, to("public"))},
			},
			want: map[string][]string{"example.com": {"eu-1.example.com"}},
		},
		{
			name: "neither listener nor route names a hostname",
			input: discovery.Input{
				Gateways:   []gatewayv1.Gateway{gateway("public", nil, listener("https", "", allNamespaces))},
				HTTPRoutes: []gatewayv1.HTTPRoute{httpRoute("team-a", "site", nil, to("public"))},
			},
			want: map[string][]string{},
		},
		{
			name: "wildcard listener and route without hostnames is reported",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{
					gateway("public", nil, listener("https", "*.example.com", allNamespaces)),
				},
				HTTPRoutes: []gatewayv1.HTTPRoute{httpRoute("team-a", "site", nil, to("public"))},
			},
			want: map[string][]string{},
			wantSkipped: []discovery.Skipped{
				{Hostname: "*.example.com", Reason: discovery.ReasonWildcard, Route: httpRef("team-a", "site")},
			},
		},
		{
			name: "listener that doesn't allow the route's namespace",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{gateway("public", nil,
					listener("admin", "admin.example.com"),
					listener("https", "api.example.com", allNamespaces),
				)},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", []string{"admin.example.com", "api.example.com"}, to("public")),
				},
			},
			want: map[string][]string{"example.com": {"api.example.com"}},
		},
		{
			name: "listener allowing only its own namespace",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{gateway("public", nil, listener("admin", "admin.example.com"))},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", nil, to("public")),
					httpRoute("infra", "admin", nil, to("public")),
				},
			},
			want: map[string][]string{"example.com": {"admin.example.com"}},
		},
		{
			name: "listener selecting a labelled namespace",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{
					gateway(
						"public",
						nil,
						listener(
							"shop",
							"shop.example.com",
							fromNamespaces(gatewayv1.NamespacesFromSelector, tierPublic),
						),
					),
				},
				HTTPRoutes: []gatewayv1.HTTPRoute{httpRoute("team-a", "shop", nil, to("public"))},
				Namespaces: []corev1.Namespace{namespace("team-a", map[string]string{"tier": "public"})},
			},
			want: map[string][]string{"example.com": {"shop.example.com"}},
		},
		{
			name: "listener selecting namespaces after the label is removed",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{
					gateway(
						"public",
						nil,
						listener(
							"shop",
							"shop.example.com",
							fromNamespaces(gatewayv1.NamespacesFromSelector, tierPublic),
						),
					),
				},
				HTTPRoutes: []gatewayv1.HTTPRoute{httpRoute("team-a", "shop", nil, to("public"))},
				Namespaces: []corev1.Namespace{namespace("team-a", nil)},
			},
			want: map[string][]string{},
		},
		{
			name: "listener allowing only another kind",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{
					gateway("public", nil, listener("https", "*.example.com", kinds("HTTPRoute"))),
				},
				GRPCRoutes: []gatewayv1.GRPCRoute{
					grpcRoute("rpc", []string{"rpc.example.com"}, to("public")),
				},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", []string{"api.example.com"}, to("public")),
				},
			},
			want: map[string][]string{"example.com": {"api.example.com"}},
		},
		{
			name: "non-HTTP listener",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{gateway("public", nil,
					listener("tls", "*.example.com", allNamespaces, onPort(8443, gatewayv1.TLSProtocolType)))},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", []string{"api.example.com"}, to("public")),
				},
			},
			want: map[string][]string{},
		},
		{
			name: "section name selects one listener",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{gateway("public", nil,
					listener("eu", "eu-1.example.com", allNamespaces),
					listener("us", "us-1.example.com", allNamespaces),
				)},
				HTTPRoutes: []gatewayv1.HTTPRoute{httpRoute("team-a", "site", nil, to("public").section("eu"))},
			},
			want: map[string][]string{"example.com": {"eu-1.example.com"}},
		},
		{
			name: "port selects listeners",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{gateway("public", nil,
					listener("https", "secure.example.com", allNamespaces),
					listener("http", "plain.example.com", allNamespaces, onPort(80, gatewayv1.HTTPProtocolType)),
				)},
				HTTPRoutes: []gatewayv1.HTTPRoute{httpRoute("team-a", "site", nil, to("public").port(80))},
			},
			want: map[string][]string{"example.com": {"plain.example.com"}},
		},
		{
			name: "same hostname from several routes",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{
					gateway("public", nil, listener("https", "", allNamespaces)),
					gateway("edge", nil, listener("https", "", allNamespaces)),
				},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", []string{"api.example.com"}, to("public")),
					httpRoute("team-b", "api", []string{"api.example.com"}, to("edge")),
				},
			},
			want: map[string][]string{"example.com": {"api.example.com"}},
		},
		{
			name: "route on a ListenerSet",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{gateway("public", nil, listener("https", "", allNamespaces))},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", []string{"api.example.com"}, to("public").listenerSet()),
				},
			},
			want: map[string][]string{},
		},
		{
			name: "gateway opts out while another serves the hostname",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{
					gateway("public", map[string]string{}, listener("https", "", allNamespaces)),
					gateway("edge", nil, listener("https", "", allNamespaces)),
				},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "api", []string{"api.example.com", "old.example.com"}, to("public")),
					httpRoute("team-b", "api", []string{"api.example.com"}, to("edge")),
				},
			},
			want: map[string][]string{"example.com": {"api.example.com"}},
		},
		{
			name: "hostname without a zone and one whose zone isn't allowed",
			input: discovery.Input{
				Gateways: []gatewayv1.Gateway{gateway("public", nil, listener("https", "", allNamespaces))},
				HTTPRoutes: []gatewayv1.HTTPRoute{
					httpRoute("team-a", "shop", []string{"shop.example.net", "api.eu.example.com"}, to("public")),
				},
			},
			want: map[string][]string{},
			wantSkipped: []discovery.Skipped{
				{
					Hostname: "api.eu.example.com", Reason: discovery.ReasonZoneNotAllowed, Zone: "eu.example.com",
					Route: httpRef("team-a", "shop"),
				},
				{Hostname: "shop.example.net", Reason: discovery.ReasonNoZone, Route: httpRef("team-a", "shop")},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolver := NewMockResolver(gomock.NewController(t))
			resolver.EXPECT().Resolve(gomock.Any()).DoAndReturn(resolve).AnyTimes()

			d := discovery.New(discovery.Params{
				Config:   discovery.Config{GatewayClasses: tt.gatewayClasses},
				Resolver: resolver,
			})

			got := d.Desired(tt.input)
			assert.Equal(t, tt.want, desired(got))
			assert.Equal(t, tt.wantSkipped, got.Skipped)
		})
	}
}

// TestDesiredServing checks a desired hostname names every route and opted-in Gateway serving it, for the Events.
func TestDesiredServing(t *testing.T) {
	resolver := NewMockResolver(gomock.NewController(t))
	resolver.EXPECT().Resolve(gomock.Any()).DoAndReturn(resolve).AnyTimes()

	d := discovery.New(discovery.Params{Resolver: resolver})

	got := d.Desired(discovery.Input{
		Gateways: []gatewayv1.Gateway{
			gateway("public", nil, listener("https", "", allNamespaces)),
			gateway("edge", nil, listener("https", "", allNamespaces)),
		},
		HTTPRoutes: []gatewayv1.HTTPRoute{httpRoute("team-b", "api", []string{"api.example.com"}, to("public"))},
		GRPCRoutes: []gatewayv1.GRPCRoute{grpcRoute("api", []string{"api.example.com"}, to("edge"))},
	})

	assert.Equal(t, map[string]discovery.Zone{"example.com": {
		Zone: exampleCom,
		Hostnames: []discovery.Hostname{{
			Name: "api.example.com",
			Routes: []discovery.RouteRef{
				{Kind: discovery.KindGRPCRoute, Namespace: "team-a", Name: "api"},
				httpRef("team-b", "api"),
			},
			Gateways: []types.NamespacedName{{Namespace: "infra", Name: "edge"}, {Namespace: "infra", Name: "public"}},
		}},
	}}, got.Zones)
}

// TestDesiredInAZoneListedForClearing skips a hostname whose owning zone is listed for clearing, naming the zone, and
// never assigns it to a shorter zone.
func TestDesiredInAZoneListedForClearing(t *testing.T) {
	resolver := NewMockResolver(gomock.NewController(t))
	resolver.EXPECT().Resolve(gomock.Any()).DoAndReturn(func(hostname string) zones.Resolution {
		if strings.HasSuffix(hostname, ".eu.example.com") {
			return zones.Resolution{Zone: euExampleCom, Outcome: zones.Clearing}
		}

		return resolve(hostname)
	}).AnyTimes()

	got := discovery.New(discovery.Params{Resolver: resolver}).Desired(discovery.Input{
		Gateways: []gatewayv1.Gateway{gateway("public", nil, listener("https", "", allNamespaces))},
		HTTPRoutes: []gatewayv1.HTTPRoute{
			httpRoute("team-a", "shop", []string{"api.eu.example.com", "api.example.com"}, to("public")),
		},
	})

	assert.Equal(t, map[string][]string{"example.com": {"api.example.com"}}, desired(got),
		"api.eu.example.com isn't assigned to example.com")
	assert.Equal(t, []discovery.Skipped{{
		Hostname: "api.eu.example.com", Reason: discovery.ReasonZoneClearing, Zone: "eu.example.com",
		Route: httpRef("team-a", "shop"),
	}}, got.Skipped)
}

// TestDesiredBeforeZonesAreListed checks nothing is desired or reported as zoneless before the first zone listing.
func TestDesiredBeforeZonesAreListed(t *testing.T) {
	resolver := NewMockResolver(gomock.NewController(t))
	resolver.EXPECT().Resolve(gomock.Any()).Return(zones.Resolution{Outcome: zones.NotListed}).AnyTimes()

	got := discovery.New(discovery.Params{Resolver: resolver}).Desired(discovery.Input{
		Gateways:   []gatewayv1.Gateway{gateway("public", nil, listener("https", "", allNamespaces))},
		HTTPRoutes: []gatewayv1.HTTPRoute{httpRoute("team-a", "shop", []string{"shop.example.net"}, to("public"))},
	})

	assert.Empty(t, got.Zones)
	assert.Empty(t, got.Skipped)
}
