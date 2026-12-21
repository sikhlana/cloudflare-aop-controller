package cloudflare

import "time"

// Zone is a Cloudflare zone the token can list.
type Zone struct {
	ID   string
	Name string
}

// Status is the deployment status of a hostname certificate or of a hostname's link.
type Status string

// The statuses Cloudflare reports for hostname certificates and links.
const (
	StatusInitializing       Status = "initializing"
	StatusPendingDeployment  Status = "pending_deployment"
	StatusActive             Status = "active"
	StatusDeploymentTimedOut Status = "deployment_timed_out"
	StatusPendingDeletion    Status = "pending_deletion"
	StatusDeleted            Status = "deleted"
	StatusDeletionTimedOut   Status = "deletion_timed_out"
)

// Certificate is a hostname certificate uploaded to a zone.
type Certificate struct {
	ID string

	// PEM is the certificate as Cloudflare lists it, without its key.
	PEM string

	Status    Status
	ExpiresOn time.Time
}

// Enabled is a link's enabled field, which Cloudflare also reports as null.
type Enabled int

const (
	// EnabledNull is a voided link, whose enabled field is null, or a hostname with no link.
	EnabledNull Enabled = iota

	// EnabledTrue is a link Cloudflare presents the certificate for.
	EnabledTrue

	// EnabledFalse is a disabled link, which also blocks zone-level AOP for the hostname.
	EnabledFalse
)

// Link is what a hostname read finds: the hostname's association with a certificate.
type Link struct {
	Hostname string

	// Linked is false when the hostname has no association at all.
	Linked bool

	CertificateID string

	// CertificatePEM is the linked certificate, as Cloudflare returns it.
	CertificatePEM string

	Enabled   Enabled
	Status    Status
	ExpiresOn time.Time
}

// Write is one hostname's link write: to a certificate, enabled, or voided.
type Write struct {
	Hostname      string
	CertificateID string

	// Void writes enabled null, removing the link, instead of enabled true. It never writes false.
	Void bool
}
