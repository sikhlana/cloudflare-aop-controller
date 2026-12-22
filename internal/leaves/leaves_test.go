package leaves_test

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.saifmahmud.name/cloudflare-aop-controller/internal/leaves"
)

var now = time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)

const day = 24 * time.Hour

// testCA is a CA the way an operator's PKI issues one, with its PEM as a kubernetes.io/tls Secret holds it.
type testCA struct {
	cert    *x509.Certificate
	certPEM []byte
	keyPEM  []byte
	key     crypto.Signer
}

func newCA(t *testing.T, name string, notAfter time.Time) testCA {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)

	return issueCA(t, name, notAfter, key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
}

func issueCA(t *testing.T, name string, notAfter time.Time, key crypto.Signer, keyPEM []byte) testCA {
	t.Helper()

	return issueCAWith(t, name, notAfter, key, keyPEM, func(*x509.Certificate) {})
}

// issueCAWith issues a self-signed certificate as issueCA does, with change applied to its template first.
func issueCAWith(t *testing.T, name string, notAfter time.Time, key crypto.Signer, keyPEM []byte,
	change func(*x509.Certificate),
) testCA {
	t.Helper()

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             now.Add(-365 * day),
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	change(tmpl)

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return testCA{
		cert:    cert,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  keyPEM,
		key:     key,
	}
}

func (c testCA) parse(t *testing.T) leaves.CA {
	t.Helper()

	ca, err := leaves.ParseCA(c.certPEM, c.keyPEM)
	require.NoError(t, err)

	return ca
}

// leaf issues a certificate from c with the given subject and expiry, as another cluster's controller would.
func (c testCA) leaf(t *testing.T, organization, commonName string, notAfter time.Time) *x509.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{Organization: []string{organization}, CommonName: commonName},
		NotBefore:    now.Add(-60 * day),
		NotAfter:     notAfter,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, key.Public(), c.key)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return cert
}

func bundle(t *testing.T, cas ...testCA) leaves.Bundle {
	t.Helper()

	var b []byte

	for _, ca := range cas {
		b = append(b, ca.certPEM...)
	}

	parsed, err := leaves.ParseBundle(b)
	require.NoError(t, err)

	return parsed
}

func TestMint(t *testing.T) {
	ca := newCA(t, "eu-1 2026a", now.Add(365*day))

	leaf, err := ca.parse(t).Mint("eu-1", 30*day, now)
	require.NoError(t, err)

	block, rest := pem.Decode([]byte(leaf.CertificatePEM))
	require.NotNil(t, block)
	assert.Equal(t, "CERTIFICATE", block.Type)
	assert.Empty(t, rest, "the leaf alone, without its CA")

	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)

	pub, ok := cert.PublicKey.(*rsa.PublicKey)
	require.True(t, ok, "an RSA key")
	assert.Equal(t, 2048, pub.N.BitLen())
	assert.True(t, cert.BasicConstraintsValid)
	assert.False(t, cert.IsCA, "an end-entity certificate")
	assert.Equal(t, x509.KeyUsageDigitalSignature, cert.KeyUsage)
	assert.Equal(t, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, cert.ExtKeyUsage, "client authentication only")
	assert.Equal(t, []string{"cloudflare-aop-controller"}, cert.Subject.Organization)
	assert.Equal(t, "eu-1", cert.Subject.CommonName)
	assert.Equal(t, now.Add(-5*time.Minute), cert.NotBefore, "a few minutes back for clock skew")
	assert.Equal(t, now.Add(30*day), cert.NotAfter)
	require.NoError(t, cert.CheckSignatureFrom(ca.cert), "signed directly by the CA")
	assert.Positive(t, cert.SerialNumber.Sign())
	assert.LessOrEqual(t, cert.SerialNumber.BitLen(), 128)
	assert.Equal(t, cert.Raw, leaf.Certificate.Raw)

	keyBlock, _ := pem.Decode([]byte(leaf.PrivateKeyPEM))
	require.NotNil(t, keyBlock)

	key, err := x509.ParsePKCS8PrivateKey(keyBlock.Bytes)
	require.NoError(t, err)

	rsaKey, ok := key.(*rsa.PrivateKey)
	require.True(t, ok)
	assert.True(t, rsaKey.PublicKey.Equal(pub), "the private key is the leaf's")

	again, err := ca.parse(t).Mint("eu-1", 30*day, now)
	require.NoError(t, err)
	assert.NotEqual(t, cert.SerialNumber, again.Certificate.SerialNumber, "random serials")
}

func TestMintNeverOutlivesTheCA(t *testing.T) {
	ca := newCA(t, "eu-1 2026a", now.Add(12*day))

	leaf, err := ca.parse(t).Mint("eu-1", 30*day, now)
	require.NoError(t, err)
	assert.Equal(t, ca.cert.NotAfter, leaf.Certificate.NotAfter)
}

func TestParseCA(t *testing.T) {
	ca := newCA(t, "eu-1 2026a", now.Add(365*day))
	other := newCA(t, "eu-1 2026b", now.Add(365*day))

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	rsaPKCS1 := issueCA(t, "rsa", now.Add(365*day), rsaKey,
		pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}))

	ecKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)

	ecDER, err := x509.MarshalECPrivateKey(ecKey)
	require.NoError(t, err)

	ecSEC1 := issueCA(
		t,
		"ec",
		now.Add(365*day),
		ecKey,
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: ecDER}),
	)

	tests := []struct {
		name    string
		cert    []byte
		key     []byte
		wantErr error
	}{
		{name: "PKCS#8 key", cert: ca.certPEM, key: ca.keyPEM},
		{name: "PKCS#1 RSA key", cert: rsaPKCS1.certPEM, key: rsaPKCS1.keyPEM},
		{name: "SEC 1 EC key", cert: ecSEC1.certPEM, key: ecSEC1.keyPEM},
		{name: "no tls.crt", key: ca.keyPEM, wantErr: leaves.ErrNoCertificate},
		{name: "no tls.key", cert: ca.certPEM, wantErr: leaves.ErrNoPrivateKey},
		{name: "key that doesn't match", cert: ca.certPEM, key: other.keyPEM, wantErr: leaves.ErrKeyMismatch},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, parseErr := leaves.ParseCA(tt.cert, tt.key)

			if tt.wantErr == nil {
				require.NoError(t, parseErr)

				return
			}

			require.ErrorIs(t, parseErr, tt.wantErr)
		})
	}
}

func TestUsable(t *testing.T) {
	current := newCA(t, "eu-1 2026b", now.Add(365*day))
	expired := newCA(t, "eu-1 2025", now.Add(-day))
	untrusted := newCA(t, "eu-1 rogue", now.Add(365*day))
	b := bundle(t, current, expired)

	require.NoError(t, leaves.Usable(current.parse(t), b, now))
	require.ErrorIs(t, leaves.Usable(expired.parse(t), b, now), leaves.ErrCAExpired)
	require.ErrorIs(t, leaves.Usable(untrusted.parse(t), b, now), leaves.ErrCANotInBundle)
}

// TestUsableRefusesACertificateThatIsntACA keeps a CA Secret holding an end-entity certificate from minting: a leaf it
// signs fails the signature check ownership uses, so it would never be recognised as own and every claim would upload
// another.
func TestUsableRefusesACertificateThatIsntACA(t *testing.T) {
	tests := map[string]func(*x509.Certificate){
		"no basic constraints": func(c *x509.Certificate) { c.BasicConstraintsValid, c.IsCA = false, false },
		"not a CA":             func(c *x509.Certificate) { c.IsCA = false },
		"key usage without certificate signing": func(c *x509.Certificate) {
			c.KeyUsage = x509.KeyUsageDigitalSignature
		},
	}

	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			require.NoError(t, err)

			keyDER, err := x509.MarshalPKCS8PrivateKey(key)
			require.NoError(t, err)

			notCA := issueCAWith(t, "eu-1 leaf", now.Add(365*day), key,
				pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), change)
			b := bundle(t, notCA)

			require.ErrorIs(t, leaves.Usable(notCA.parse(t), b, now), leaves.ErrNotCA)

			minted, err := notCA.parse(t).Mint("eu-1", 30*day, now)
			require.NoError(t, err)

			policy := leaves.Policy{Name: "eu-1", Bundle: b, RenewBefore: 10 * day}
			assert.False(t, policy.Owned(minted.Certificate), "why: what it signs is never own")
		})
	}
}

// TestUsableVersion1CA accepts a version 1 self-signed CA, which has no extensions: the signature check ownership uses
// enforces basic constraints and key usage only on version 3 certificates, so its leaves are owned.
func TestUsableVersion1CA(t *testing.T) {
	v1 := newV1CA(t, "eu-1 v1", now.Add(365*day))
	require.Equal(t, 1, v1.cert.Version)

	b := bundle(t, v1)
	ca := v1.parse(t)
	require.NoError(t, leaves.Usable(ca, b, now))

	minted, err := ca.Mint("eu-1", 30*day, now)
	require.NoError(t, err)

	policy := leaves.Policy{Name: "eu-1", Bundle: b, RenewBefore: 10 * day}
	assert.True(t, policy.Owned(minted.Certificate))
}

// newV1CA returns a version 1 self-signed CA: a version 3 one's fields without its version and extensions, signed again.
func newV1CA(t *testing.T, name string, notAfter time.Time) testCA {
	t.Helper()

	v3 := newCA(t, name, notAfter)

	var tbs struct {
		Version    int `asn1:"optional,explicit,default:0,tag:0"`
		Serial     *big.Int
		Algorithm  asn1.RawValue
		Issuer     asn1.RawValue
		Validity   asn1.RawValue
		Subject    asn1.RawValue
		PublicKey  asn1.RawValue
		Extensions asn1.RawValue `asn1:"optional,explicit,tag:3"`
	}

	_, err := asn1.Unmarshal(v3.cert.RawTBSCertificate, &tbs)
	require.NoError(t, err)

	v1TBS, err := asn1.Marshal(struct {
		Serial    *big.Int
		Algorithm asn1.RawValue
		Issuer    asn1.RawValue
		Validity  asn1.RawValue
		Subject   asn1.RawValue
		PublicKey asn1.RawValue
	}{tbs.Serial, tbs.Algorithm, tbs.Issuer, tbs.Validity, tbs.Subject, tbs.PublicKey})
	require.NoError(t, err)

	digest := sha256.Sum256(v1TBS)
	sig, err := v3.key.Sign(rand.Reader, digest[:], crypto.SHA256)
	require.NoError(t, err)

	der, err := asn1.Marshal(struct {
		TBS       asn1.RawValue
		Algorithm asn1.RawValue
		Signature asn1.BitString
	}{asn1.RawValue{FullBytes: v1TBS}, tbs.Algorithm, asn1.BitString{Bytes: sig, BitLength: len(sig) * 8}})
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return testCA{
		cert:    cert,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  v3.keyPEM,
		key:     v3.key,
	}
}

func TestParseBundle(t *testing.T) {
	a := newCA(t, "eu-1 2026a", now.Add(365*day))
	b := newCA(t, "us-1 2026a", now.Add(365*day))

	corrupt := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not a certificate")})

	tests := []struct {
		name    string
		bundle  []byte
		wantErr error
	}{
		{name: "two CAs", bundle: append(append([]byte{}, a.certPEM...), b.certPEM...)},
		{name: "empty", bundle: nil, wantErr: leaves.ErrEmptyBundle},
		{name: "no PEM at all", bundle: []byte("hello"), wantErr: leaves.ErrEmptyBundle},
		{
			name: "a corrupt certificate", bundle: append(append([]byte{}, a.certPEM...), corrupt...),
			wantErr: leaves.ErrUnparsableBundle,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := leaves.ParseBundle(tt.bundle)

			if tt.wantErr == nil {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, tt.wantErr)
		})
	}
}

func TestOwnership(t *testing.T) {
	previous := newCA(t, "eu-1 2026a", now.Add(365*day))
	current := newCA(t, "eu-1 2026b", now.Add(365*day))
	sibling := newCA(t, "us-1 2026a", now.Add(365*day))
	rogue := newCA(t, "rogue", now.Add(365*day))

	policy := leaves.Policy{Name: "eu-1", Bundle: bundle(t, previous, current, sibling), RenewBefore: 10 * day}

	tests := []struct {
		name        string
		cert        *x509.Certificate
		wantOwned   bool
		wantTrusted bool
	}{
		{
			name:        "own name signed by the current CA",
			cert:        current.leaf(t, "cloudflare-aop-controller", "eu-1", now.Add(20*day)),
			wantOwned:   true,
			wantTrusted: true,
		},
		{
			name:        "own name signed by a previous CA the bundle holds",
			cert:        previous.leaf(t, "cloudflare-aop-controller", "eu-1", now.Add(20*day)),
			wantOwned:   true,
			wantTrusted: true,
		},
		{
			name:        "expired own leaf is still owned",
			cert:        previous.leaf(t, "cloudflare-aop-controller", "eu-1", now.Add(-day)),
			wantOwned:   true,
			wantTrusted: true,
		},
		{
			name:        "sibling's leaf",
			cert:        sibling.leaf(t, "cloudflare-aop-controller", "us-1", now.Add(20*day)),
			wantTrusted: true,
		},
		{
			name: "own name without a trusted signature",
			cert: rogue.leaf(t, "cloudflare-aop-controller", "eu-1", now.Add(20*day)),
		},
		{
			name:        "own common name in another organization",
			cert:        current.leaf(t, "someone-else", "eu-1", now.Add(20*day)),
			wantTrusted: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantOwned, policy.Owned(tt.cert))
			assert.Equal(t, tt.wantTrusted, policy.Trusted(tt.cert))
		})
	}
}

func TestStale(t *testing.T) {
	previous := newCA(t, "eu-1 2026a", now.Add(365*day))
	current := newCA(t, "eu-1 2026b", now.Add(365*day))
	policy := leaves.Policy{Name: "eu-1", Bundle: bundle(t, previous, current), RenewBefore: 10 * day}
	ca := current.parse(t)

	tests := []struct {
		name string
		cert *x509.Certificate
		want bool
	}{
		{name: "current CA, 20 days left", cert: current.leaf(t, "cloudflare-aop-controller", "eu-1", now.Add(20*day))},
		{
			name: "current CA, at the renewal point",
			cert: current.leaf(t, "cloudflare-aop-controller", "eu-1", now.Add(10*day)),
			want: true,
		},
		{
			name: "previous CA, 25 days left",
			cert: previous.leaf(t, "cloudflare-aop-controller", "eu-1", now.Add(25*day)),
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, policy.Stale(tt.cert, ca, now))
		})
	}
}

// TestStaleWithAnExpiringCA covers a CA expiring within the renewal point: a leaf is rotated for time only when a new
// one from the current CA would outlive it, so leaves capped at the CA's expiry don't rotate on every pass.
func TestStaleWithAnExpiringCA(t *testing.T) {
	previous := newCA(t, "eu-1 2026a", now.Add(365*day))
	expiring := newCA(t, "eu-1 2026b", now.Add(8*day))
	renewed := issueCA(t, "eu-1 2026b", now.Add(365*day), expiring.key, expiring.keyPEM)
	next := newCA(t, "eu-1 2027a", now.Add(365*day))
	policy := leaves.Policy{
		Name:        "eu-1",
		Bundle:      bundle(t, previous, expiring, renewed, next),
		RenewBefore: 10 * day,
	}

	capped, err := expiring.parse(t).Mint("eu-1", 30*day, now)
	require.NoError(t, err)
	require.Equal(t, expiring.cert.NotAfter, capped.Certificate.NotAfter, "the leaf is capped at the CA's expiry")

	tests := []struct {
		name    string
		cert    *x509.Certificate
		current testCA
		want    bool
	}{
		{
			name:    "leaf capped at an expiring current CA",
			cert:    capped.Certificate,
			current: expiring,
		},
		{
			name:    "the same leaf once its CA is re-issued, same key, for a year",
			cert:    capped.Certificate,
			current: renewed,
			want:    true,
		},
		{
			name:    "the same leaf once the Secret switches to another CA with a year left",
			cert:    capped.Certificate,
			current: next,
			want:    true,
		},
		{
			name:    "previous CA's leaf while the current CA expires sooner",
			cert:    previous.leaf(t, "cloudflare-aop-controller", "eu-1", now.Add(25*day)),
			current: expiring,
			want:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, policy.Stale(tt.cert, tt.current.parse(t), now))
		})
	}
}

func TestFresh(t *testing.T) {
	sibling := newCA(t, "us-1 2026a", now.Add(365*day))
	policy := leaves.Policy{Name: "eu-1", Bundle: bundle(t, sibling), RenewBefore: 10 * day}

	tests := []struct {
		name string
		left time.Duration
		want bool
	}{
		{name: "25 days left", left: 25 * day, want: true},
		{name: "inside its owner's renewal window, above half this renewal point", left: 7 * day, want: true},
		{name: "exactly half the renewal point", left: 5 * day},
		{name: "3 days left", left: 3 * day},
		{name: "expired", left: -day},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cert := sibling.leaf(t, "cloudflare-aop-controller", "us-1", now.Add(tt.left))
			assert.Equal(t, tt.want, policy.Fresh(cert, now))
		})
	}
}

func TestParseCertificate(t *testing.T) {
	ca := newCA(t, "eu-1 2026a", now.Add(365*day))

	leaf, err := ca.parse(t).Mint("eu-1", 30*day, now)
	require.NoError(t, err)

	got, err := leaves.ParseCertificate(leaf.CertificatePEM)
	require.NoError(t, err)
	assert.Equal(t, leaf.Certificate.Raw, got.Raw)

	_, err = leaves.ParseCertificate("not PEM")
	require.ErrorIs(t, err, leaves.ErrNoCertificate)
}
