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
	"go.saifmahmud.name/pkg/telemetry/metric"
	"go.saifmahmud.name/pkg/telemetry/trace"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cleanup"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/config"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/controller"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/discovery"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/kube"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/links"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/metrics"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/zones"
)

// Name is the program's name: its root command, its config file and env prefix, and its telemetry service name.
const Name = "cloudflare-aop-controller"

// New returns the program's kernel. Its Command and Run are the one way every command runs an app. Each app it builds
// is the process's only one, so it also installs the process-wide loggers.
func New() kernel.App {
	return kernel.New(kernel.Options{
		Format: log.FormatJSON,
		Config: Config,
		Shared: fx.Options(ProcessLoggers(), Modules()),
	})
}

// ProcessLoggers makes the app's logger controller-runtime's and klog's, as kernel makes it slog's default. Both are
// process-wide and klog's is safe to set only before anything logs through it, so a process lists this once, in the
// first app it builds: New does, and tests that build several apps in one process list it on their own once.
func ProcessLoggers() fx.Option {
	return fx.Invoke(installLoggers)
}

// Config loads the operator config, given --config's path, empty for the search.
func Config(path string) fx.Option {
	return config.Provide(Name, path)
}

// Modules returns the graph every command shares: its three tiers, with metrics on controller-runtime's Prometheus
// registry.
func Modules() fx.Option {
	return fx.Options(
		PrometheusMeterProvider(),
		InfrastructureModules(),
		DomainModules(),
		ServiceModules(),
	)
}

// PrometheusMeterProvider supplies the app's MeterProvider: OpenTelemetry's Prometheus exporter on controller-runtime's
// registry, which the metrics server serves. Tests running several controllers in one process list the tiers without
// it and supply each controller its own provider through metric.AsMeterProvider, since they share the registry.
func PrometheusMeterProvider() fx.Option {
	return fx.Provide(metric.AsMeterProvider(metrics.NewMeterProvider))
}

// InfrastructureModules returns the tier the others build on: telemetry, logging, the Kubernetes client and manager,
// the Cloudflare client, the HTTP stack and the probes. It needs a MeterProvider supplied through
// metric.AsMeterProvider, as Modules does with PrometheusMeterProvider.
func InfrastructureModules() fx.Option {
	version := cli.ReadBuildInfo().Version

	return fx.Options(
		telemetry.Module,
		trace.Module,
		metric.Module,
		telemetry.WithServiceName(Name),
		telemetry.WithServiceVersion(version),
		log.WithMiddleware(telemetry.LogMiddleware{}),
		log.ProvideMiddleware(newDebugRecords),
		kube.Module,
		cloudflare.Module,
		httpserver.Module,
		httphealth.Module,
		httphealth.WithComponentName(Name),
		httphealth.WithComponentVersion(version),
	)
}

// DomainModules returns the domain tier: what the controller knows about zones, hostnames, leaves and links, with
// nothing about how it's run, and the readiness checks on its dependencies.
func DomainModules() fx.Option {
	return fx.Options(
		zones.Module,
		discovery.Module,
		links.Module,
		httphealth.ProvideCheck("cache", kube.NewCacheCheck),
	)
}

// ServiceModules returns the service tier: the controller, the cleanup command's clearing, and the servers a command
// runs.
func ServiceModules() fx.Option {
	return fx.Options(
		controller.Module,
		cleanup.Module,
		fx.Provide(newCleanupState),
		metrics.Module,
	)
}

// newCleanupState is the cleanup command's ClusterState: the controller's, read through the manager's API reader, since
// the command starts no cache.
func newCleanupState(p controller.ClusterStateParams) cleanup.ClusterState {
	return controller.NewClusterStateOn(p.Manager.GetAPIReader(), p)
}

// installLoggers makes logger controller-runtime's and klog's. Without it controller-runtime drops its own records and
// warns with a stack trace.
func installLoggers(logger *slog.Logger) {
	ctrl.SetLogger(logr.FromSlogHandler(logger.Handler()))
	klog.SetSlogLogger(logger)
}
