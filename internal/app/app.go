// Package app assembles the program's fx graph. Every command builds its app from New, so they all share one graph
// and differ only in the runners they opt in to.
package app

import (
	"log/slog"

	"github.com/go-logr/logr"
	"go.uber.org/fx"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"

	"go.saifmahmud.name/pkg/cli"
	"go.saifmahmud.name/pkg/http/httphealth"
	"go.saifmahmud.name/pkg/http/httpserver"
	"go.saifmahmud.name/pkg/kernel"
	"go.saifmahmud.name/pkg/log"
	"go.saifmahmud.name/pkg/telemetry"
	"go.saifmahmud.name/pkg/telemetry/trace"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/config"
)

// Name is the program's name: its root command, its config file and env prefix, and its telemetry service name.
const Name = "cloudflare-aop-controller"

// New returns the program's kernel. Its Command and Run are the one way every command runs an app.
func New() kernel.App {
	return kernel.New(kernel.Options{
		Format: log.FormatJSON,
		Config: Config,
		Shared: Modules(),
	})
}

// Config loads the operator config, given --config's path, empty for the search.
func Config(path string) fx.Option {
	return config.Provide(Name, path)
}

// Modules returns the graph every command shares: its three tiers.
func Modules() fx.Option {
	return fx.Options(
		InfrastructureModules(),
		DomainModules(),
		ServiceModules(),
	)
}

// InfrastructureModules returns the tier the others build on: telemetry, logging, controller-runtime's and klog's
// loggers, the HTTP stack and the probes.
func InfrastructureModules() fx.Option {
	version := cli.ReadBuildInfo().Version

	return fx.Options(
		telemetry.Module,
		trace.Module,
		telemetry.WithServiceName(Name),
		telemetry.WithServiceVersion(version),
		log.WithMiddleware(telemetry.LogMiddleware{}),
		fx.Invoke(installLoggers),
		httpserver.Module,
		httphealth.Module,
		httphealth.WithComponentName(Name),
		httphealth.WithComponentVersion(version),
	)
}

// DomainModules returns the domain tier: what the controller knows about zones, hostnames, leaves and links, with
// nothing about how it's run.
func DomainModules() fx.Option {
	return fx.Options()
}

// ServiceModules returns the service tier: the controller and the servers a command runs.
func ServiceModules() fx.Option {
	return fx.Options()
}

// installLoggers makes the app's logger controller-runtime's and klog's, as kernel makes it slog's default: both are
// process-wide, and without them controller-runtime drops its own records and warns with a stack trace.
func installLoggers(logger *slog.Logger) {
	ctrl.SetLogger(logr.FromSlogHandler(logger.Handler()))
	klog.SetSlogLogger(logger)
}
