package controller

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/source"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/zones"
)

// controllerName names the zone controller in controller-runtime's logs and metrics.
const controllerName = "zones"

// SetupWithManager registers the zone controller and the zone-list runnable with the manager. Its workqueue keys are
// zones, fed by the zone list's channel and by every watched object: any change to a Gateway, GatewayClass, route,
// Namespace, the CA Secret or the bundle ConfigMap enqueues every managed zone, and the key standing for no zone. A zone
// listed for clearing comes only from the zone list's channel, so a watched change never clears it again. Like the
// manager's every controller, it warms up on standbys, so their caches sync before they lead.
func (r *Reconciler) SetupWithManager(mgr manager.Manager, z *zones.Zones) error {
	known := &zoneSet{zones: map[string]cloudflare.Zone{}}

	listed := source.TypedChannel[cloudflare.Zone, cloudflare.Zone](z.Events(),
		handler.TypedFuncs[cloudflare.Zone, cloudflare.Zone]{
			GenericFunc: func(_ context.Context, e event.TypedGenericEvent[cloudflare.Zone],
				q workqueue.TypedRateLimitingInterface[cloudflare.Zone],
			) {
				if e.Object != noZone && !z.Clearing(e.Object.Name) {
					known.add(e.Object)
				}

				q.Add(e.Object)
			},
		})

	everyZone := handler.TypedEnqueueRequestsFromMapFunc(func(context.Context, client.Object) []cloudflare.Zone {
		return append(known.list(), noZone)
	})

	logger := mgr.GetLogger().WithValues("controller", controllerName)

	b := builder.TypedControllerManagedBy[cloudflare.Zone](mgr).
		Named(controllerName).
		WithOptions(crcontroller.TypedOptions[cloudflare.Zone]{
			MaxConcurrentReconciles: maxConcurrentZones,
			SkipNameValidation:      new(r.skipNames),
		}).
		WithLogConstructor(func(zone *cloudflare.Zone) logr.Logger {
			if zone == nil {
				return logger
			}

			return logger.WithValues("zone", zone.Name)
		}).
		WatchesRawSource(listed)

	for _, obj := range []client.Object{
		&gatewayv1.Gateway{},
		&gatewayv1.GatewayClass{},
		&gatewayv1.HTTPRoute{},
		&gatewayv1.GRPCRoute{},
		&corev1.Namespace{},
		&corev1.Secret{},
		&corev1.ConfigMap{},
	} {
		b = b.WatchesRawSource(source.TypedKind(mgr.GetCache(), obj, everyZone))
	}

	if err := b.Complete(r); err != nil {
		return fmt.Errorf("creating the zone controller: %w", err)
	}

	if err := mgr.Add(z.Runnable(r.timing.ResyncInterval)); err != nil {
		return fmt.Errorf("adding the zone list to the manager: %w", err)
	}

	return nil
}

// zoneSet holds every managed zone the zone list has sent, by name, for the watches to enqueue: a zone sent again with
// a new ID replaces the old.
type zoneSet struct {
	mu    sync.Mutex
	zones map[string]cloudflare.Zone
}

func (s *zoneSet) add(zone cloudflare.Zone) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.zones[zone.Name] = zone
}

func (s *zoneSet) list() []cloudflare.Zone {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.SortedFunc(
		maps.Values(s.zones),
		func(a, b cloudflare.Zone) int { return strings.Compare(a.Name, b.Name) },
	)
}
