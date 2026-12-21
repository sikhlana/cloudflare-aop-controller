package metrics

import (
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/fx"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"go.saifmahmud.name/pkg/http/httpserver"
)

// Name is the metrics server's name.
const Name = "metrics"

// Module declares the metrics server, built only in the commands that run it, serving controller-runtime's Prometheus
// registry, which holds controller-runtime's metrics and, through the app's MeterProvider, the controller's own.
var Module = fx.Module("metrics",
	httpserver.ProvideServer(Name, func(c Config) httpserver.Spec {
		return httpserver.Spec{
			Config:  c.Config,
			Handler: promhttp.HandlerFor(crmetrics.Registry, promhttp.HandlerOpts{}),
		}
	}),
)
