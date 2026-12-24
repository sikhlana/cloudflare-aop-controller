package cleanup

import (
	"context"
	"fmt"

	"go.uber.org/fx"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
)

// fieldManager names the cleanup command's scale patch to the API server. The patch takes the Deployment's replicas
// out of whoever applied them and records no owner, so Helm re-applies them without force.
const fieldManager = "cloudflare-aop-controller-cleanup"

// ScalerParams is what NewScaler takes from the graph.
type ScalerParams struct {
	fx.In

	Manager   manager.Manager
	Namespace kube.Namespace
}

// NewScaler returns the Scaler that patches Deployments in the controller's namespace through the manager's client,
// which writes straight to the API server with no cache started.
func NewScaler(p ScalerParams) Scaler {
	return scaler{client: p.Manager.GetClient(), namespace: string(p.Namespace)}
}

type scaler struct {
	client    client.Client
	namespace string
}

// ScaleToZero patches the Deployment's scale subresource, the one write RBAC grants on it, to 0 replicas.
func (s scaler) ScaleToZero(ctx context.Context, name string) error {
	deployment := &appsv1.Deployment{Namespace: s.namespace, Name: name}

	err := s.client.SubResource("scale").Patch(ctx, deployment,
		client.RawPatch(types.MergePatchType, []byte(`{"spec":{"replicas":0}}`)),
		client.WithSubResourceBody(&autoscalingv1.Scale{}), client.FieldOwner(fieldManager))
	if err != nil {
		return fmt.Errorf("scaling to 0: %w", err)
	}

	return nil
}
