package kube

import (
	"go.uber.org/fx"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

// Module provides the rest config (from KUBECONFIG, the in-cluster service account or ~/.kube/config), the
// controller's namespace and the manager. Nothing is built until a command's runners need it.
var Module = fx.Module("kube",
	fx.Provide(
		config.GetConfig,
		NewNamespace,
		NewManager,
	),
)
