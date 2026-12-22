// Package leavestest issues test CAs and leaves, as an operator's PKI and other clusters' controllers would, for the
// tests of packages that judge certificates.
package leavestest

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
)

// longAgo starts every test certificate's validity, so only NotAfter matters.
var longAgo = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// CA is a test CA with its PEM, as a kubernetes.io/tls Secret holds it.
type CA struct {
	Certificate *x509.Certificate
	CertPEM     []byte
	KeyPEM      []byte
	key         crypto.Signer
}

// NewCA returns a CA named name that expires at notAfter.
func NewCA(t testing.TB, name string, notAfter time.Time) CA {
	t.Helper()

	return newCA(t, name, notAfter, true)
}

// NewNotCA returns a self-signed end-entity certificate and its key, as a CA Secret wrongly holding one would.
func NewNotCA(t testing.TB, name string, notAfter time.Time) CA {
	t.Helper()

	return newCA(t, name, notAfter, false)
}

func newCA(t testing.TB, name string, notAfter time.Time, isCA bool) CA {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             longAgo,
		NotAfter:              notAfter,
		IsCA:                  isCA,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return CA{
		Certificate: cert,
		CertPEM:     pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		KeyPEM:      pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}),
		key:         key,
	}
}

// Parse returns the CA as leaves reads it from the CA Secret.
func (c CA) Parse(t testing.TB) leaves.CA {
	t.Helper()

	ca, err := leaves.ParseCA(c.CertPEM, c.KeyPEM)
	require.NoError(t, err)

	return ca
}

// Leaf returns the PEM of a leaf c signs for cluster, as that cluster's controller mints it, expiring at notAfter.
func (c CA) Leaf(t testing.TB, cluster string, notAfter time.Time) string {
	t.Helper()

	return c.Issue(t, pkix.Name{Organization: []string{leaves.Organization}, CommonName: cluster}, notAfter)
}

// Issue returns the PEM of a client certificate c signs with any subject, expiring at notAfter.
func (c CA) Issue(t testing.TB, subject pkix.Name, notAfter time.Time) string {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      subject,
		NotBefore:    longAgo,
		NotAfter:     notAfter,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.Certificate, key.Public(), c.key)
	require.NoError(t, err)

	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// Bundle returns the trusted-siblings bundle holding cas.
func Bundle(t testing.TB, cas ...CA) leaves.Bundle {
	t.Helper()

	var b []byte

	for _, ca := range cas {
		b = append(b, ca.CertPEM...)
	}

	bundle, err := leaves.ParseBundle(b)
	require.NoError(t, err)

	return bundle
}
