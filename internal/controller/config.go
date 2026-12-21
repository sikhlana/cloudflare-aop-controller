// Package controller reconciles each managed zone: it links the zone's desired hostnames, rotates this cluster's leaves
// and voids the links it no longer needs.
package controller

import (
	"errors"
	"time"

	"go.saifmahmud.name/pkg/config/configvalidator"
)

const (
	// DefaultResyncInterval is how often every desired and recorded hostname is re-read.
	DefaultResyncInterval = 10 * time.Minute

	// DefaultAdoptedRecheckInterval is how often adopted links are re-read.
	DefaultAdoptedRecheckInterval = time.Minute
)

// ErrRecheckAboveResync is an adopted re-check interval longer than the resync interval.
var ErrRecheckAboveResync = errors.New("must not be longer than the resync interval")

// TimingConfig is how often the controller re-reads Cloudflare.
type TimingConfig struct {
	// ResyncInterval is how often the controller re-reads every desired and recorded hostname, and the zone list.
	ResyncInterval time.Duration `mapstructure:"resync_interval" validate:"gt=0"`

	// AdoptedRecheckInterval is how often adopted links are re-read, and how long a hostname stays undesired before its
	// link is voided.
	AdoptedRecheckInterval time.Duration `mapstructure:"adopted_recheck_interval" validate:"gt=0"`
}

// Validate returns [ErrRecheckAboveResync] under adopted_recheck_interval when it's longer than the resync interval.
func (c TimingConfig) Validate() error {
	if c.AdoptedRecheckInterval > c.ResyncInterval {
		return &configvalidator.Error{Key: "adopted_recheck_interval", Err: ErrRecheckAboveResync}
	}

	return nil
}
