// Package discovery works out which exact hostnames each managed zone must link, from the Gateways that opted in and
// the routes they accepted.
package discovery

// Config is the operator config for discovery.
type Config struct {
	// GatewayClasses, when not empty, narrows the opted-in Gateways to those of these classes.
	GatewayClasses []string `mapstructure:"gateway_classes"`
}
