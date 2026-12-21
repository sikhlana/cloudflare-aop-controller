package leaves

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"time"
)

var (
	// ErrEmptyBundle is a trust bundle holding no certificate.
	ErrEmptyBundle = errors.New("the trust bundle holds no certificate")

	// ErrUnparsableBundle is a trust bundle with a certificate that can't be read.
	ErrUnparsableBundle = errors.New("the trust bundle holds a certificate that can't be read")
)

// Bundle is the trusted-siblings bundle: the CA certificates of every cluster that may serve the same hostnames.
type Bundle struct {
	cas []*x509.Certificate
}

// ParseBundle reads every certificate in the bundle's PEM, skipping other blocks.
func ParseBundle(bundlePEM []byte) (Bundle, error) {
	var b Bundle

	for rest := bundlePEM; ; {
		var block *pem.Block

		if block, rest = pem.Decode(rest); block == nil {
			break
		}

		if block.Type != pemCertificate {
			continue
		}

		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return Bundle{}, fmt.Errorf("%w: %w", ErrUnparsableBundle, err)
		}

		b.cas = append(b.cas, cert)
	}

	if len(b.cas) == 0 {
		return Bundle{}, ErrEmptyBundle
	}

	return b, nil
}

// Holds reports whether the bundle holds the certificate itself.
func (b Bundle) Holds(cert *x509.Certificate) bool {
	return slices.ContainsFunc(b.cas, cert.Equal)
}

// Trusts reports whether some CA in the bundle signed cert. It checks the signature only, not the validity period, so
// an expired leaf is still recognised.
func (b Bundle) Trusts(cert *x509.Certificate) bool {
	return slices.ContainsFunc(b.cas, func(ca *x509.Certificate) bool { return cert.CheckSignatureFrom(ca) == nil })
}

// Policy decides which certificates in a zone are this cluster's own, which of those need replacing, and which
// sibling leaves may be adopted.
type Policy struct {
	Name        ClusterName
	Bundle      Bundle
	RenewBefore time.Duration
}

// Owned reports whether cert is one of this cluster's leaves: its subject names the cluster, and a CA in the bundle
// signed it. Ownership follows the name, not the current CA, so a CA change orphans nothing, and the signature keeps a
// certificate that only claims the name from ever being voided or deleted.
func (p Policy) Owned(cert *x509.Certificate) bool {
	return cert.Subject.CommonName == string(p.Name) &&
		slices.Equal(cert.Subject.Organization, []string{Organization}) &&
		p.Bundle.Trusts(cert)
}

// Trusted reports whether a CA in the bundle signed cert, whoever owns it.
func (p Policy) Trusted(cert *x509.Certificate) bool {
	return p.Bundle.Trusts(cert)
}

// Stale reports whether an owned leaf needs replacing: ca, the current CA, didn't sign it; or no more of its validity
// is left at now than the renewal point and a new leaf from ca would outlive it. A leaf already capped at an expiring
// CA's expiry isn't replaced for time, so it doesn't rotate on every pass until the CA does.
func (p Policy) Stale(cert *x509.Certificate, ca CA, now time.Time) bool {
	if cert.CheckSignatureFrom(ca.Certificate) != nil {
		return true
	}

	return cert.NotAfter.Sub(now) <= p.RenewBefore && ca.Certificate.NotAfter.After(cert.NotAfter)
}

// Fresh reports whether a sibling's leaf stays valid for more than half the renewal point after now, so a link to it
// may be adopted: its owner renews it before any sibling would claim it.
func (p Policy) Fresh(cert *x509.Certificate, now time.Time) bool {
	return cert.NotAfter.Sub(now) > p.RenewBefore/2
}

// ParseCertificate reads the first certificate in PEM, as Cloudflare returns a hostname certificate.
func ParseCertificate(certPEM string) (*x509.Certificate, error) {
	return firstCertificate([]byte(certPEM))
}

func firstCertificate(certPEM []byte) (*x509.Certificate, error) {
	for rest := certPEM; ; {
		var block *pem.Block

		if block, rest = pem.Decode(rest); block == nil {
			return nil, ErrNoCertificate
		}

		if block.Type == pemCertificate {
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return nil, fmt.Errorf("reading the certificate: %w", err)
			}

			return cert, nil
		}
	}
}
