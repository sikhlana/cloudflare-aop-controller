// Package leaves mints this cluster's leaf certificates and recognises its own among a zone's certificates.
package leaves

import (
	"errors"
	"time"

	"go.saifmahmud.name/pkg/config/configvalidator"
)

const (
	// DefaultLifetime is how long a new leaf is valid.
	DefaultLifetime = 30 * 24 * time.Hour

	// DefaultRenewBefore is the renewal point: how long before expiry a leaf is replaced.
	DefaultRenewBefore = 10 * 24 * time.Hour
)

var (
	// ErrInvalidClusterName is a cluster name holding anything but lowercase letters, digits and hyphens.
	ErrInvalidClusterName = errors.New("only lowercase letters, digits and hyphens are allowed")

	// ErrRenewBeforeNotBelowLifetime is a renewal point no shorter than the leaf lifetime, which would replace every
	// leaf as soon as it was minted.
	ErrRenewBeforeNotBelowLifetime = errors.New("must be shorter than the leaf lifetime")
)

// ClusterName is this cluster's stable identity, unique among the clusters that share a zone. Every leaf names it,
// and it decides which leaves are this cluster's own.
type ClusterName string

// Validate returns [ErrInvalidClusterName] when the name holds anything but lowercase letters, digits and hyphens.
func (n ClusterName) Validate() error {
	for _, r := range n {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return ErrInvalidClusterName
		}
	}

	return nil
}

// Config is the operator config for this cluster's leaves.
type Config struct {
	// Lifetime is how long a new leaf is valid, never past the CA's own expiry.
	Lifetime time.Duration `mapstructure:"lifetime" validate:"gt=0"`

	// RenewBefore is the renewal point: a leaf is replaced once no more than this is left of its validity. Half of it
	// is the freshness bar for adopting a sibling's link.
	RenewBefore time.Duration `mapstructure:"renew_before" validate:"gt=0"`
}

// Validate returns [ErrRenewBeforeNotBelowLifetime] under renew_before when the renewal point isn't shorter than the
// lifetime.
func (c Config) Validate() error {
	if c.RenewBefore >= c.Lifetime {
		return &configvalidator.Error{Key: "renew_before", Err: ErrRenewBeforeNotBelowLifetime}
	}

	return nil
}
