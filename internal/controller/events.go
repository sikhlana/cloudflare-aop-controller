package controller

//go:generate go tool mockgen -destination=mock_events_test.go -package=controller_test . Events

import (
	"context"
	"fmt"
	"strings"

	"go.uber.org/fx"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
)

// eventSource is the controller Events name as their reporter.
const eventSource = "cloudflare-aop-controller"

// gatewayKind is the Gateway's kind, for Events about one.
const gatewayKind = "Gateway"

// Events records Kubernetes Events, about an object and optionally a related one. NewEvents implements it with
// client-go's core Event recorder.
type Events interface {
	Eventf(regarding, related runtime.Object, eventtype, reason, action, note string, args ...any)
}

// EventsParams is what NewEvents takes from the graph.
type EventsParams struct {
	fx.In

	Lifecycle fx.Lifecycle
	Manager   manager.Manager
}

// NewEvents returns Events recorded as core Events through client-go's recorder, each in the namespace of the object
// it's about. Unlike the events.k8s.io recorder, which folds Events with one object, reason and action into a series
// keeping the first message, it keeps Events with different messages apart, combining only similar ones after 10 in 10
// minutes, and rate-limits them per reason and message. Its broadcaster starts sending with the app and stops with it.
func NewEvents(p EventsParams) (Events, error) {
	client, err := corev1client.NewForConfigAndClient(p.Manager.GetConfig(), p.Manager.GetHTTPClient())
	if err != nil {
		return nil, fmt.Errorf("creating the Events client: %w", err)
	}

	broadcaster := record.NewBroadcaster(record.WithCorrelatorOptions(record.CorrelatorOptions{SpamKeyFunc: spamKey}))

	p.Lifecycle.Append(fx.Hook{
		OnStart: func(context.Context) error {
			broadcaster.StartRecordingToSink(&corev1client.EventSinkImpl{Interface: client.Events("")})

			return nil
		},
		OnStop: func(context.Context) error {
			broadcaster.Shutdown()

			return nil
		},
	})

	return coreEvents{
		recorder: broadcaster.NewRecorder(p.Manager.GetScheme(), corev1.EventSource{Component: eventSource}),
	}, nil
}

// spamKey rate-limits Events per object, type, reason and message, where client-go's default keys them per object and
// type only: a burst of one failure's Events on a Gateway would otherwise starve every later report about it.
func spamKey(e *corev1.Event) string {
	o := e.InvolvedObject

	return strings.Join([]string{
		e.Source.Component, o.APIVersion, o.Kind, o.Namespace, o.Name, string(o.UID), e.Type, e.Reason, e.Message,
	}, "\x00")
}

// coreEvents records Events through a core recorder, which has no field for the related object or the action.
type coreEvents struct {
	recorder record.EventRecorder
}

func (e coreEvents) Eventf(regarding, _ runtime.Object, eventtype, reason, _, note string, args ...any) {
	e.recorder.Eventf(regarding, eventtype, reason, note, args...)
}

// gatewayRef refers to a Gateway, as an Event's regarding object.
func (r *Reconciler) gatewayRef(ctx context.Context, gw types.NamespacedName) *corev1.ObjectReference {
	return r.state.Reference(ctx, gatewayKind, gw)
}

// routeRef refers to a route, as an Event's regarding object.
func (r *Reconciler) routeRef(ctx context.Context, route discovery.RouteRef) *corev1.ObjectReference {
	return r.state.Reference(ctx, route.Kind, types.NamespacedName{Namespace: route.Namespace, Name: route.Name})
}
