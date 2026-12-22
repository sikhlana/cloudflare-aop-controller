package leaves

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"time"
)

const (
	// Organization is the organization every leaf's subject names, beside the cluster name as its common name.
	Organization = "cloudflare-aop-controller"

	keyBits = 2048

	// serialBits is the size of a leaf's random serial number.
	serialBits = 128

	// clockSkew backdates a leaf's NotBefore, so a Cloudflare clock running behind accepts it at once.
	clockSkew = 5 * time.Minute

	pemCertificate = "CERTIFICATE"
	pemPrivateKey  = "PRIVATE KEY"
)

var (
	// ErrNoCertificate is PEM holding no certificate, such as a CA Secret without tls.crt.
	ErrNoCertificate = errors.New("no certificate")

	// ErrNoPrivateKey is a CA Secret whose tls.key holds no private key it can read.
	ErrNoPrivateKey = errors.New("no private key")

	// ErrKeyMismatch is a CA Secret whose private key doesn't match its certificate.
	ErrKeyMismatch = errors.New("the private key doesn't match the certificate")

	// ErrCAExpired is a CA whose certificate has expired.
	ErrCAExpired = errors.New("the CA certificate has expired")

	// ErrCANotInBundle is a CA the trusted-siblings bundle doesn't hold, whose leaves origins would refuse.
	ErrCANotInBundle = errors.New("the trust bundle doesn't hold the CA certificate")

	// ErrNotCA is a CA Secret whose version 3 certificate isn't a CA: no basic constraints marking it one, or a key usage
	// without certificate signing. A leaf it signs fails every signature check, so it would never be recognised as own.
	ErrNotCA = errors.New("the certificate isn't a CA")
)

// CA is the cluster CA, from the CA Secret: its certificate and the key that signs this cluster's new leaves.
type CA struct {
	Certificate *x509.Certificate
	key         crypto.Signer
}

// ParseCA reads a kubernetes.io/tls Secret's tls.crt and tls.key: the first certificate, and a PKCS #8, PKCS #1 or
// SEC 1 private key that matches it.
func ParseCA(certPEM, keyPEM []byte) (CA, error) {
	cert, err := firstCertificate(certPEM)
	if err != nil {
		return CA{}, err
	}

	key, err := parsePrivateKey(keyPEM)
	if err != nil {
		return CA{}, err
	}

	pub, ok := key.Public().(interface{ Equal(x crypto.PublicKey) bool })

	if !ok || !pub.Equal(cert.PublicKey) {
		return CA{}, ErrKeyMismatch
	}

	return CA{Certificate: cert, key: key}, nil
}

// Usable returns nil when ca may mint at now: its certificate is a CA, hasn't expired, and the bundle holds it. Minting
// with a CA the bundle doesn't hold would upload leaves the origins refuse.
func Usable(ca CA, bundle Bundle, now time.Time) error {
	cert := ca.Certificate

	// As CheckSignatureFrom, which ownership uses, only a version 3 certificate's extensions can rule it out.
	if cert.Version == 3 &&
		(!cert.BasicConstraintsValid || !cert.IsCA || (cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageCertSign == 0)) {
		return ErrNotCA
	}

	if !now.Before(ca.Certificate.NotAfter) {
		return ErrCAExpired
	}

	if !bundle.Holds(ca.Certificate) {
		return ErrCANotInBundle
	}

	return nil
}

// Leaf is a minted client certificate and its private key, as PEM to upload. The key exists only in memory and in the
// upload to Cloudflare.
type Leaf struct {
	Certificate    *x509.Certificate
	CertificatePEM string
	PrivateKeyPEM  string
}

// Mint returns a leaf for the cluster: an RSA-2048 end-entity certificate for client authentication only, whose
// subject names the cluster, valid from a few minutes before now for lifetime but never past the CA's own expiry, and
// signed directly by the CA. Check Usable first.
func (ca CA) Mint(name ClusterName, lifetime time.Duration, now time.Time) (Leaf, error) {
	key, err := rsa.GenerateKey(rand.Reader, keyBits)
	if err != nil {
		return Leaf{}, fmt.Errorf("generating the leaf key: %w", err)
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), serialBits))
	if err != nil {
		return Leaf{}, fmt.Errorf("generating the leaf serial: %w", err)
	}

	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{Organization: []string{Organization}, CommonName: string(name)},
		NotBefore:             now.Add(-clockSkew),
		NotAfter:              minTime(now.Add(lifetime), ca.Certificate.NotAfter),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Certificate, &key.PublicKey, ca.key)
	if err != nil {
		return Leaf{}, fmt.Errorf("signing the leaf: %w", err)
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return Leaf{}, fmt.Errorf("reading the signed leaf: %w", err)
	}

	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return Leaf{}, fmt.Errorf("encoding the leaf key: %w", err)
	}

	return Leaf{
		Certificate:    cert,
		CertificatePEM: string(pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: der})),
		PrivateKeyPEM:  string(pem.EncodeToMemory(&pem.Block{Type: pemPrivateKey, Bytes: keyDER})),
	}, nil
}

// parsePrivateKey reads the first private key block in PKCS #8, PKCS #1 or SEC 1 form, as crypto/tls does.
func parsePrivateKey(keyPEM []byte) (crypto.Signer, error) {
	for rest := keyPEM; ; {
		var block *pem.Block

		if block, rest = pem.Decode(rest); block == nil {
			return nil, ErrNoPrivateKey
		}

		var (
			key any
			err error
		)

		switch block.Type {
		case pemPrivateKey:
			key, err = x509.ParsePKCS8PrivateKey(block.Bytes)
		case "RSA PRIVATE KEY":
			key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
		case "EC PRIVATE KEY":
			key, err = x509.ParseECPrivateKey(block.Bytes)
		default:
			continue
		}

		signer, ok := key.(crypto.Signer)

		if err != nil || !ok {
			return nil, ErrNoPrivateKey
		}

		return signer, nil
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}

	return b
}
