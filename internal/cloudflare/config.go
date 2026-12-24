// Package cloudflare adapts Cloudflare's API to the calls the controller makes, paced by the configured rate.
package cloudflare

import (
	"errors"
	"slices"

	"go.saifmahmud.name/pkg/config/configvalidator"
	"go.saifmahmud.name/pkg/config/configvalue"
)

// DefaultRequestsPerSecond is the rate of Cloudflare calls when the operator sets none.
const DefaultRequestsPerSecond = 1.0

var (
	// ErrMissingAPIToken is a config with no API token.
	ErrMissingAPIToken = errors.New("no api token given")

	// ErrClearedZoneAllowed is a zone listed for clearing that the allowlist also holds.
	ErrClearedZoneAllowed = errors.New("a zone listed for clearing is also in the zone allowlist")
)

// Config is the operator config for Cloudflare's API.
type Config struct {
	// APIToken authenticates every call: a literal, or a file: URI re-read as the file rotates.
	APIToken configvalue.String `mapstructure:"api_token"`

	// Zones, when not empty, is the allowlist of zone names the controller manages among those the token can list.
	Zones []string `mapstructure:"zones"`

	// ClearZones are the zones the leader clears of this cluster's links and leaves. A listed zone is never managed,
	// with or without an allowlist.
	ClearZones []string `mapstructure:"clear_zones"`

	// RequestsPerSecond is the most Cloudflare calls this cluster makes per second, with no burst above one call.
	RequestsPerSecond float64 `mapstructure:"requests_per_second" validate:"gt=0"`
}

// Validate returns [ErrMissingAPIToken] under api_token when no token is given, and [ErrClearedZoneAllowed] under
// clear_zones when the allowlist holds a zone listed for clearing.
func (c Config) Validate() error {
	var errs []error

	if !c.APIToken.IsSet() {
		errs = append(errs, &configvalidator.Error{Key: "api_token", Err: ErrMissingAPIToken})
	}

	if slices.ContainsFunc(c.ClearZones, func(zone string) bool { return slices.Contains(c.Zones, zone) }) {
		errs = append(errs, &configvalidator.Error{Key: "clear_zones", Err: ErrClearedZoneAllowed})
	}

	return errors.Join(errs...)
}
