package controller

import (
	"go.uber.org/fx"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"go.saifmahmud.name/pkg/kernelrun"
)

// DefaultRunnerName is the runner ProvideRunner registers.
const DefaultRunnerName = "controller"

// RunnerParams is what the runner takes from the graph.
type RunnerParams struct {
	fx.In

	Manager manager.Manager
}

// ProvideRunner opts a command in to running the manager. The run returns nil once its context ends and the manager
// has stopped, and an error when the leader loses its lease, which kernelrun reports as a crash.
func ProvideRunner() fx.Option {
	return kernelrun.ProvideRunner(DefaultRunnerName, newRunner)
}

func newRunner(p RunnerParams) kernelrun.Func {
	return p.Manager.Start
}
