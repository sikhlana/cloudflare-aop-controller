// Package metrics serves the Prometheus metrics: controller-runtime's and the controller's own.
package metrics

import "go.saifmahmud.name/pkg/http/httpserver"

// DefaultPort is the metrics server's port.
const DefaultPort = 8090

// Config is the metrics server's operator config: its listener's settings. A type of its own, so it reaches this
// package through internal/config's fx.Out apart from the health server's.
type Config struct {
	httpserver.Config `mapstructure:",squash"`
}
