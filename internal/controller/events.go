package controller

//go:generate go tool mockgen -destination=mock_events_test.go -package=controller_test . Events

import (
	"go.uber.org/fx"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
)

// eventSource is the controller Events name as their reporter.
const eventSource = "cloudflare-aop-controller"

// gatewayKind is the Gateway's kind, for Events about one.
const gatewayKind = "Gateway"

// Events records Kubernetes Events, about an object and optionally a related one. controller-runtime's event recorder
// implements it.
type Events interface {
	Eventf(regarding, related runtime.Object, eventtype, reason, action, note string, args ...any)
}

// EventsParams is what NewEvents takes from the graph.
type EventsParams struct {
	fx.In

	Manager manager.Manager
}

// NewEvents returns the manager's event recorder, which writes Events in the namespace of the object each is about.
func NewEvents(p EventsParams) Events {
	return p.Manager.GetEventRecorder(eventSource)
}

// gatewayRef refers to a Gateway, as an Event's regarding object, without reading it.
func gatewayRef(gw types.NamespacedName) *corev1.ObjectReference {
	return &corev1.ObjectReference{
		APIVersion: gatewayv1.GroupVersion.String(),
		Kind:       gatewayKind,
		Namespace:  gw.Namespace,
		Name:       gw.Name,
	}
}

// routeRef refers to a route, as an Event's regarding object, without reading it.
func routeRef(r discovery.RouteRef) *corev1.ObjectReference {
	return &corev1.ObjectReference{
		APIVersion: gatewayv1.GroupVersion.String(),
		Kind:       r.Kind,
		Namespace:  r.Namespace,
		Name:       r.Name,
	}
}
