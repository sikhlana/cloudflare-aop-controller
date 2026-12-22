package links

import (
	"crypto/x509"
	"time"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
)

// Action is what to do with a hostname's link after reading it.
type Action int

const (
	// Keep leaves an own link to a fresh leaf that is active or still deploying.
	Keep Action = iota

	// AwaitRotation leaves an own link to a stale leaf that is active or still deploying: only the zone's rotation
	// repoints it.
	AwaitRotation

	// Rewrite writes an own link that failed to deploy or is being removed again, to the shard's current leaf or, during
	// a rotation, to its target.
	Rewrite

	// Adopt leaves a link to a fresh sibling leaf the bundle trusts that is active or still deploying, and re-checks it
	// at the adopted re-check interval.
	Adopt

	// Claim links the hostname to this cluster's leaf, enabled.
	Claim

	// Void removes an undesired own link by writing enabled null, never false.
	Void

	// Forget leaves an undesired hostname that doesn't point at an own leaf as it is, and drops it from the record.
	Forget
)

var actionNames = [...]string{"keep", "await rotation", "rewrite", "adopt", "claim", "void", "forget"}

// String names the action, as decision logs do.
func (a Action) String() string {
	if int(a) < len(actionNames) {
		return actionNames[a]
	}

	return "unknown"
}

// Writes reports whether the action writes the hostname's link.
func (a Action) Writes() bool {
	return a == Rewrite || a == Claim || a == Void
}

// Decide returns what to do with a hostname from a read of its link alone, desired or not, as of now. ca is the current
// CA, or nil when none is usable; own links are then kept, since nothing could replace them. It never voids or
// rewrites a link it can't show points at an own leaf.
func Decide(link cloudflare.Link, desired bool, policy leaves.Policy, ca *leaves.CA, now time.Time) Action {
	var own, trusted, fresh bool

	cert := linkedCertificate(link)

	if cert != nil {
		own = policy.Owned(cert)
		trusted = policy.Trusted(cert)
		fresh = policy.Fresh(cert, now)
	}

	if !desired {
		if own {
			return Void
		}

		return Forget
	}

	switch {
	case link.Enabled != cloudflare.EnabledTrue:
		return Claim
	case own && failedOrGoing(link.Status):
		return Rewrite
	case own && ca != nil && policy.Stale(cert, *ca, now):
		return AwaitRotation
	case own:
		return Keep
	case trusted && fresh && !failedOrGoing(link.Status):
		return Adopt
	default:
		return Claim
	}
}

// failedOrGoing reports whether a link's status says it failed to deploy or is being removed. Any other status, a
// status Cloudflare adds later included, counts as active or still deploying, so nothing is rewritten on a guess.
func failedOrGoing(s cloudflare.Status) bool {
	switch s {
	case cloudflare.StatusDeploymentTimedOut, cloudflare.StatusPendingDeletion, cloudflare.StatusDeleted,
		cloudflare.StatusDeletionTimedOut:
		return true
	case cloudflare.StatusInitializing, cloudflare.StatusPendingDeployment, cloudflare.StatusActive:
		return false
	default:
		return false
	}
}

// linkedCertificate returns the certificate a link points at, or nil for a hostname with no link, a voided link, or a
// certificate that can't be read, none of which is trusted or owned.
func linkedCertificate(link cloudflare.Link) *x509.Certificate {
	if !link.Linked || link.Enabled == cloudflare.EnabledNull {
		return nil
	}

	cert, err := leaves.ParseCertificate(link.CertificatePEM)
	if err != nil {
		return nil
	}

	return cert
}
