package controller

//go:generate go tool mockgen -destination=mock_cloudflare_test.go -package=controller_test . Cloudflare

import (
	"context"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/cloudflare"
)

// Cloudflare is Cloudflare's API as the controller uses it, one hostname per link write. internal/cloudflare's Client
// implements it, paced by the configured rate; a context marked with cloudflare.Periodic waits behind change-driven
// calls.
type Cloudflare interface {
	// ListZones returns every zone the token can list, or an error if any page fails.
	ListZones(ctx context.Context) ([]cloudflare.Zone, error)

	// ListCertificates returns every hostname certificate uploaded to the zone, with its PEM.
	ListCertificates(ctx context.Context, zoneID string) ([]cloudflare.Certificate, error)

	// Upload uploads a leaf and its private key to the zone as a hostname certificate.
	Upload(ctx context.Context, zoneID, certificatePEM, privateKeyPEM string) (cloudflare.Certificate, error)

	// Delete deletes a hostname certificate from the zone.
	Delete(ctx context.Context, zoneID, certificateID string) error

	// ReadHostname reads a hostname's link; one with no association reads as unlinked, not as an error.
	ReadHostname(ctx context.Context, zoneID, hostname string) (cloudflare.Link, error)

	// WriteHostname writes one hostname's link.
	WriteHostname(ctx context.Context, zoneID string, w cloudflare.Write) error
}
