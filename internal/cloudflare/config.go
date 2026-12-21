// Package cloudflare adapts Cloudflare's API to the calls the controller makes, paced by the configured rate.
package cloudflare

import (
	"errors"

	"go.saifmahmud.name/pkg/config/configvalidator"
	"go.saifmahmud.name/pkg/config/configvalue"
)

// DefaultRequestsPerSecond is the rate of Cloudflare calls when the operator sets none.
const DefaultRequestsPerSecond = 1.0

// ErrMissingAPIToken is a config with no API token.
var ErrMissingAPIToken = errors.New("no api token given")

// Config is the operator config for Cloudflare's API.
type Config struct {
	// APIToken authenticates every call: a literal, or a file: URI re-read as the file rotates.
	APIToken configvalue.String `mapstructure:"api_token"`

	// Zones, when not empty, is the allowlist of zone names the controller manages among those the token can list.
	Zones []string `mapstructure:"zones"`

	// RequestsPerSecond is the most Cloudflare calls this cluster makes per second, with no burst above one call.
	RequestsPerSecond float64 `mapstructure:"requests_per_second" validate:"gt=0"`
}

// Validate returns [ErrMissingAPIToken] under api_token when no token is given.
func (c Config) Validate() error {
	if !c.APIToken.IsSet() {
		return &configvalidator.Error{Key: "api_token", Err: ErrMissingAPIToken}
	}

	return nil
}
