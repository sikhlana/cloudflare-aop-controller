package discovery

//go:generate go tool mockgen -destination=mock_resolver_test.go -package=discovery_test . Resolver

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"go.uber.org/fx"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/zones"
)

// Annotation opts a Gateway in when its value is exactly "true".
const Annotation = "cloudflare-aop.saifmahmud.name/enabled"

// The route kinds discovery follows.
const (
	KindHTTPRoute = "HTTPRoute"
	KindGRPCRoute = "GRPCRoute"
)

const (
	gatewayGroup = "gateway.networking.k8s.io"
	gatewayKind  = "Gateway"
)

// Resolver resolves a hostname to its owning zone. internal/zones' Zones implements it.
type Resolver interface {
	Resolve(hostname string) zones.Resolution
}

// Input is the cluster state discovery reads, from the manager's cache. GatewayClasses carry nothing it needs: the
// class filter matches each Gateway's class name.
type Input struct {
	Gateways   []gatewayv1.Gateway
	HTTPRoutes []gatewayv1.HTTPRoute
	GRPCRoutes []gatewayv1.GRPCRoute
	Namespaces []corev1.Namespace
}

// RouteRef names a route.
type RouteRef struct {
	Kind      string
	Namespace string
	Name      string
}

// Hostname is a desired hostname with every route and opted-in Gateway serving it, sorted.
type Hostname struct {
	Name     string
	Routes   []RouteRef
	Gateways []types.NamespacedName
}

// Zone is a managed zone's desired hostnames, sorted by name.
type Zone struct {
	Zone      cloudflare.Zone
	Hostnames []Hostname
}

// Reason is why a hostname a route serves is skipped.
type Reason int

const (
	// ReasonWildcard is a hostname still a wildcard after listener matching, which can't be linked.
	ReasonWildcard Reason = iota + 1

	// ReasonNoZone is a hostname no listed zone owns.
	ReasonNoZone

	// ReasonZoneNotAllowed is a hostname whose owning zone is outside the allowlist.
	ReasonZoneNotAllowed

	// ReasonZoneClearing is a hostname whose owning zone is listed for clearing.
	ReasonZoneClearing
)

// Skipped is a hostname a route serves that isn't desired, and why, for an Event on the route. Zone names the owning
// zone for ReasonZoneNotAllowed and ReasonZoneClearing.
type Skipped struct {
	Hostname string
	Reason   Reason
	Zone     string
	Route    RouteRef
}

// Result is the desired state: each managed zone's hostnames, by zone name, and the hostnames skipped, sorted.
// Hostnames resolved before the first complete zone listing are in neither.
type Result struct {
	Zones   map[string]Zone
	Skipped []Skipped
}

// Params is what New takes from the graph.
type Params struct {
	fx.In

	Config   Config
	Resolver Resolver
}

// Discovery computes the desired hostnames from the opted-in Gateways and the routes they accepted.
type Discovery struct {
	classes  []string
	resolver Resolver
}

// New returns a Discovery for the configured GatewayClasses.
func New(p Params) *Discovery {
	return &Discovery{classes: p.Config.GatewayClasses, resolver: p.Resolver}
}

// route is what discovery reads of an HTTPRoute or a GRPCRoute.
type route struct {
	ref        RouteRef
	parentRefs []gatewayv1.ParentReference
	parents    []gatewayv1.RouteParentStatus
	hostnames  []gatewayv1.Hostname
}

// Desired returns the hostnames each managed zone must link: for every route a Gateway accepted, each hostname the
// route shares with a listener of that Gateway that takes it, the more specific of the two, resolved to its zone.
func (d *Discovery) Desired(in Input) Result {
	gateways := map[types.NamespacedName]*gatewayv1.Gateway{}

	for i := range in.Gateways {
		gw := &in.Gateways[i]

		if gw.Annotations[Annotation] == "true" && (len(d.classes) == 0 ||
			slices.Contains(d.classes, string(gw.Spec.GatewayClassName))) {
			gateways[types.NamespacedName{Namespace: gw.Namespace, Name: gw.Name}] = gw
		}
	}

	namespaces := make(map[string]labels.Set, len(in.Namespaces))

	for _, ns := range in.Namespaces {
		namespaces[ns.Name] = ns.Labels
	}

	b := &builder{resolver: d.resolver, zones: map[string]*zoneHosts{}, skipped: map[Skipped]bool{}}
	m := matcher{gateways: gateways, namespaces: namespaces, found: b.add}

	for _, r := range in.HTTPRoutes {
		m.route(route{
			ref:        RouteRef{Kind: KindHTTPRoute, Namespace: r.Namespace, Name: r.Name},
			parentRefs: r.Spec.ParentRefs,
			parents:    r.Status.Parents,
			hostnames:  r.Spec.Hostnames,
		})
	}

	for _, r := range in.GRPCRoutes {
		m.route(route{
			ref:        RouteRef{Kind: KindGRPCRoute, Namespace: r.Namespace, Name: r.Name},
			parentRefs: r.Spec.ParentRefs,
			parents:    r.Status.Parents,
			hostnames:  r.Spec.Hostnames,
		})
	}

	return b.result()
}

// matcher finds the hostnames each route serves through the opted-in Gateways' listeners, as the Gateway API defines
// listener matching: route status says only that some listener of a parent accepted the route.
type matcher struct {
	gateways   map[types.NamespacedName]*gatewayv1.Gateway
	namespaces map[string]labels.Set
	found      func(hostname string, r RouteRef, gw types.NamespacedName)
}

func (m matcher) route(r route) {
	hostnames := r.hostnames

	if len(hostnames) == 0 {
		hostnames = []gatewayv1.Hostname{""}
	}

	for _, status := range r.parents {
		ref := status.ParentRef

		if !accepted(status.Conditions) || !isGateway(ref) || !referenced(r, ref) {
			continue
		}

		key := types.NamespacedName{
			Namespace: string(ptrOr(ref.Namespace, gatewayv1.Namespace(r.ref.Namespace))),
			Name:      string(ref.Name),
		}

		gw, ok := m.gateways[key]

		if !ok {
			continue
		}

		for i := range gw.Spec.Listeners {
			l := &gw.Spec.Listeners[i]

			if !m.takes(l, ref, gw.Namespace, r) {
				continue
			}

			for _, h := range hostnames {
				if host, matched := matchHost(string(ptrOr(l.Hostname, "")), string(h)); matched {
					m.found(host, r.ref, key)
				}
			}
		}
	}
}

// takes reports whether listener l takes route r through parent reference ref: the section and port the reference
// names, an HTTP or HTTPS protocol, and the namespaces and kinds the listener allows.
func (m matcher) takes(l *gatewayv1.Listener, ref gatewayv1.ParentReference, gatewayNamespace string, r route) bool {
	switch {
	case ref.SectionName != nil && *ref.SectionName != l.Name,
		ref.Port != nil && *ref.Port != l.Port,
		l.Protocol != gatewayv1.HTTPProtocolType && l.Protocol != gatewayv1.HTTPSProtocolType:
		return false
	}

	allowed := l.AllowedRoutes

	if allowed == nil {
		allowed = &gatewayv1.AllowedRoutes{}
	}

	return m.allowsNamespace(allowed.Namespaces, gatewayNamespace, r.ref.Namespace) && allowsKind(allowed.Kinds, r)
}

func (m matcher) allowsNamespace(ns *gatewayv1.RouteNamespaces, gatewayNamespace, routeNamespace string) bool {
	from := gatewayv1.NamespacesFromSame

	if ns != nil && ns.From != nil {
		from = *ns.From
	}

	switch from {
	case gatewayv1.NamespacesFromAll:
		return true
	case gatewayv1.NamespacesFromSelector:
		selector, err := metav1.LabelSelectorAsSelector(ns.Selector)

		return err == nil && selector.Matches(m.namespaces[routeNamespace])
	case gatewayv1.NamespacesFromSame:
		return routeNamespace == gatewayNamespace
	case gatewayv1.NamespacesFromNone:
		return false
	default:
		return false
	}
}

func allowsKind(kinds []gatewayv1.RouteGroupKind, r route) bool {
	if len(kinds) == 0 {
		return true
	}

	return slices.ContainsFunc(kinds, func(k gatewayv1.RouteGroupKind) bool {
		return string(ptrOr(k.Group, gatewayGroup)) == gatewayGroup && string(k.Kind) == r.ref.Kind
	})
}

// matchHost returns the more specific of a listener's and a route's hostname when they intersect. An empty hostname
// matches any; a wildcard matches any hostname under it, at any depth, but not its own apex.
func matchHost(listener, route string) (string, bool) {
	switch {
	case listener == "":
		return route, route != ""
	case route == "" || route == listener:
		return listener, true
	case covers(listener, route):
		return route, true
	case covers(route, listener):
		return listener, true
	default:
		return "", false
	}
}

func covers(wildcard, hostname string) bool {
	return strings.HasPrefix(wildcard, "*.") && strings.HasSuffix(hostname, wildcard[1:])
}

func accepted(conditions []metav1.Condition) bool {
	for _, c := range conditions {
		if c.Type == string(gatewayv1.RouteConditionAccepted) {
			return c.Status == metav1.ConditionTrue
		}
	}

	return false
}

// isGateway reports whether ref names a Gateway: routes attached through a ListenerSet aren't followed.
func isGateway(ref gatewayv1.ParentReference) bool {
	return string(ptrOr(ref.Group, gatewayGroup)) == gatewayGroup && string(ptrOr(ref.Kind, gatewayKind)) == gatewayKind
}

// referenced reports whether the route still names the parent its status is about.
func referenced(r route, ref gatewayv1.ParentReference) bool {
	namespace := ptrOr(ref.Namespace, gatewayv1.Namespace(r.ref.Namespace))

	return slices.ContainsFunc(r.parentRefs, func(p gatewayv1.ParentReference) bool {
		return isGateway(p) && p.Name == ref.Name &&
			ptrOr(p.Namespace, gatewayv1.Namespace(r.ref.Namespace)) == namespace
	})
}

func ptrOr[T any](p *T, fallback T) T {
	if p == nil {
		return fallback
	}

	return *p
}

// builder collects the hostnames the routes serve into the result.
type builder struct {
	resolver Resolver
	zones    map[string]*zoneHosts
	skipped  map[Skipped]bool
}

type zoneHosts struct {
	zone      cloudflare.Zone
	hostnames map[string]*serving
}

type serving struct {
	routes   map[RouteRef]bool
	gateways map[types.NamespacedName]bool
}

func (b *builder) add(hostname string, r RouteRef, gw types.NamespacedName) {
	if strings.HasPrefix(hostname, "*.") {
		b.skipped[Skipped{Hostname: hostname, Reason: ReasonWildcard, Route: r}] = true

		return
	}

	res := b.resolver.Resolve(hostname)

	switch res.Outcome {
	case zones.Resolved:
	case zones.NoZone:
		b.skipped[Skipped{Hostname: hostname, Reason: ReasonNoZone, Route: r}] = true

		return
	case zones.NotAllowed:
		b.skipped[Skipped{Hostname: hostname, Reason: ReasonZoneNotAllowed, Zone: res.Zone.Name, Route: r}] = true

		return
	case zones.Clearing:
		b.skipped[Skipped{Hostname: hostname, Reason: ReasonZoneClearing, Zone: res.Zone.Name, Route: r}] = true

		return
	case zones.NotListed:
		return
	}

	z, ok := b.zones[res.Zone.Name]

	if !ok {
		z = &zoneHosts{zone: res.Zone, hostnames: map[string]*serving{}}
		b.zones[res.Zone.Name] = z
	}

	s, ok := z.hostnames[hostname]

	if !ok {
		s = &serving{routes: map[RouteRef]bool{}, gateways: map[types.NamespacedName]bool{}}
		z.hostnames[hostname] = s
	}

	s.routes[r] = true
	s.gateways[gw] = true
}

func (b *builder) result() Result {
	res := Result{Zones: make(map[string]Zone, len(b.zones))}

	for name, z := range b.zones {
		zone := Zone{Zone: z.zone}

		for _, host := range slices.Sorted(maps.Keys(z.hostnames)) {
			s := z.hostnames[host]
			zone.Hostnames = append(zone.Hostnames, Hostname{
				Name:     host,
				Routes:   slices.SortedFunc(maps.Keys(s.routes), compareRoutes),
				Gateways: slices.SortedFunc(maps.Keys(s.gateways), compareNames),
			})
		}

		res.Zones[name] = zone
	}

	res.Skipped = slices.SortedFunc(maps.Keys(b.skipped), func(a, b Skipped) int {
		return cmp.Or(
			strings.Compare(a.Hostname, b.Hostname),
			compareRoutes(a.Route, b.Route),
			cmp.Compare(a.Reason, b.Reason),
		)
	})

	return res
}

func compareRoutes(a, b RouteRef) int {
	return cmp.Or(
		strings.Compare(a.Kind, b.Kind),
		strings.Compare(a.Namespace, b.Namespace),
		strings.Compare(a.Name, b.Name),
	)
}

func compareNames(a, b types.NamespacedName) int {
	return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
}
