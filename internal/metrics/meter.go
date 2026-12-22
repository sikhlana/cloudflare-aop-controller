package metrics

import (
	"fmt"

	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.uber.org/fx"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// MeterProviderParams is what NewMeterProvider takes from the graph.
type MeterProviderParams struct {
	fx.In

	Lifecycle fx.Lifecycle
	Resource  *resource.Resource
}

// NewMeterProvider returns the app's MeterProvider, for telemetry/metric's AsMeterProvider: an SDK provider whose
// reader is OpenTelemetry's Prometheus exporter on controller-runtime's registry, so the metrics server serves the
// controller's instruments beside controller-runtime's. It adds no Go or process collectors, which controller-runtime
// registers, and no instrumentation scope labels, so a series carries only its instrument's attributes. It shuts the
// provider down when the app stops.
func NewMeterProvider(p MeterProviderParams) (*sdkmetric.MeterProvider, error) {
	exporter, err := otelprom.New(otelprom.WithRegisterer(crmetrics.Registry), otelprom.WithoutScopeInfo())
	if err != nil {
		return nil, fmt.Errorf("creating the Prometheus exporter: %w", err)
	}

	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter), sdkmetric.WithResource(p.Resource))
	p.Lifecycle.Append(fx.StopHook(provider.Shutdown))

	return provider, nil
}
