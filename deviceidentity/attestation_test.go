package deviceidentity

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func key(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func issue(t *testing.T, cert, parent *x509.Certificate, public crypto.PublicKey, signer crypto.Signer) string {
	t.Helper()
	der, err := x509.CreateCertificate(rand.Reader, cert, parent, public, signer)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func anchorFixture(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	caKey := key(t)
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test device CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign,
	}
	root := issue(t, ca, ca, caKey.Public(), caKey)
	path := filepath.Join(t.TempDir(), "root.pem")
	if err := os.WriteFile(path, []byte(root), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NEXUS_DEVICE_CA_FILE", path)
	if err := ValidateConfig(); err != nil {
		t.Fatal(err)
	}
	return ca, caKey
}

func leaf() *x509.Certificate {
	uri, _ := url.Parse(DeviceURI(12, "desktop-α"))
	return &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "test device"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs:        []*url.URL{uri},
	}
}

func encodePublic(t *testing.T, k crypto.PublicKey) string {
	t.Helper()
	b, err := x509.MarshalPKIXPublicKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func TestAttestation(t *testing.T) {
	ca, signer := anchorFixture(t)
	k := key(t)
	pub := encodePublic(t, k.Public())
	cert := issue(t, leaf(), ca, k.Public(), signer)
	if err := Verify(cert, pub, 12, "desktop-α"); err != nil {
		t.Fatal(err)
	}
	if Verify(cert, pub, 13, "desktop-α") == nil || Verify(cert, pub, 12, "desktop-β") == nil ||
		Verify(cert, encodePublic(t, key(t).Public()), 12, "desktop-α") == nil {
		t.Fatal("attestation not bound to product, device and key")
	}
	for _, bad := range []string{"", "malformed", cert + cert, cert + "extra", cert[:len(cert)/2]} {
		if Verify(bad, pub, 12, "desktop-α") == nil {
			t.Fatal("accepted invalid PEM")
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*x509.Certificate)
	}{
		{"expired", func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Second) }},
		{"future", func(c *x509.Certificate) { c.NotBefore = time.Now().Add(time.Minute) }},
		{"server", func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth} }},
		{"any", func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageAny} }},
		{"no-usage", func(c *x509.Certificate) { c.ExtKeyUsage = nil }},
		{"ca", func(c *x509.Certificate) { c.IsCA = true }},
		{"not-signing", func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageKeyAgreement }},
		{"multiple-identities", func(c *x509.Certificate) { c.URIs = append(c.URIs, c.URIs[0]) }},
		{"no-uri", func(c *x509.Certificate) { c.URIs = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := leaf()
			tc.change(c)
			if Verify(issue(t, c, ca, k.Public(), signer), pub, 12, "desktop-α") == nil {
				t.Fatal("unexpectedly valid certificate")
			}
		})
	}
	anchorFixture(t)
	if Verify(cert, pub, 12, "desktop-α") == nil {
		t.Fatal("accepted wrong trust root")
	}
}

func TestTrustConfiguration(t *testing.T) {
	t.Setenv("NEXUS_DEVICE_CA_FILE", "")
	if err := os.Unsetenv("NEXUS_DEVICE_CA_FILE"); err != nil {
		t.Fatal(err)
	}
	if Verify("", "", 1, "desktop") != nil || ValidateConfig() != nil {
		t.Fatal("optional policy enabled unexpectedly")
	}
	path := filepath.Join(t.TempDir(), "bad-ca")
	if err := os.WriteFile(path, []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"", path, path + "-missing"} {
		t.Setenv("NEXUS_DEVICE_CA_FILE", v)
		if Verify("", "", 1, "desktop") == nil || ValidateConfig() == nil {
			t.Fatal("invalid trust anchor disabled security")
		}
	}
}

func TestTPMInput(t *testing.T) {
	for _, handle := range []string{"", "device.ctx", "0x80000000", "0x8100000e;", "0x81xyz012", "--help"} {
		if _, err := OpenTPM(handle); err == nil {
			t.Fatal("invalid handle")
		}
	}
	s := new(tpmSigner)
	if _, err := s.Sign(rand.Reader, make([]byte, 32), crypto.SHA384); err == nil {
		t.Fatal("unexpected hash algorithm")
	}
	if _, err := s.Sign(rand.Reader, make([]byte, 16), crypto.SHA256); err == nil {
		t.Fatal("unexpected digest size")
	}
}

// Set only for an isolated provisioned test key or swtpm instance.
func TestTPMSign(t *testing.T) {
	handle := os.Getenv("NEXUS_TEST_TPM_HANDLE")
	if handle == "" {
		t.Skip("set NEXUS_TEST_TPM_HANDLE to use a provisioned test TPM")
	}
	signer, err := OpenTPM(handle)
	if err != nil {
		t.Fatal(err)
	}
	challenge := sha256.Sum256([]byte(rand.Text()))
	sig, err := signer.Sign(rand.Reader, challenge[:], crypto.SHA256)
	if err != nil || !ecdsa.VerifyASN1(signer.Public().(*ecdsa.PublicKey), challenge[:], sig) {
		t.Fatal("invalid hardware signature")
	}
	if path := os.Getenv("NEXUS_TEST_TPM_ATTESTATION"); path != "" {
		pem, err := os.ReadFile(path)
		if err != nil || os.Getenv("NEXUS_DEVICE_CA_FILE") == "" {
			t.Fatal("missing test certificates")
		}
		if err := Verify(string(pem), encodePublic(t, signer.Public()), 5, "desktop-7"); err != nil {
			t.Fatal(err)
		}
	}
	ca, issuer := anchorFixture(t)
	cert := issue(t, leaf(), ca, signer.Public(), issuer)
	if err := Verify(cert, encodePublic(t, signer.Public()), 12, "desktop-α"); err != nil {
		t.Fatal(err)
	}
}

func TestAttestationDeadline(t *testing.T) {
	ca, signer := anchorFixture(t)
	k := key(t)
	pub := encodePublic(t, k.Public())
	for _, offset := range []time.Duration{-time.Hour, time.Hour} {
		c := leaf()
		c.NotAfter = ca.NotAfter.Add(offset)
		cert := issue(t, c, ca, k.Public(), signer)
		deadline, err := VerifyWithDeadline(cert, pub, 12, "desktop-α")
		expected := ca.NotAfter.Add(min(0, offset)).Truncate(time.Second)
		if err != nil || !deadline.Equal(expected) {
			t.Fatalf("deadline %v, expected %v: %v", deadline, expected, err)
		}
	}
}

func TestPolicyRetainsPathAndReloadsCA(t *testing.T) {
	t.Setenv("NEXUS_DEVICE_CA_FILE", "")
	empty := PolicyFromEnv()
	ca, signer := anchorFixture(t)
	policy := PolicyFromEnv()
	path := os.Getenv("NEXUS_DEVICE_CA_FILE")
	device := key(t)
	public := encodePublic(t, device.Public())
	before := issue(t, leaf(), ca, device.Public(), signer)

	nextCA, nextSigner := anchorFixture(t)
	after := issue(t, leaf(), nextCA, device.Public(), nextSigner)
	verify := func(cert string, want bool) {
		t.Helper()
		until, err := policy.VerifyWithDeadline(cert, public, 12, "desktop-α")
		if (err == nil) != want || want && until.IsZero() {
			t.Fatalf("verification success = %v, want %v", err == nil, want)
		}
	}
	if empty.ValidateConfig() == nil {
		t.Fatal("an explicitly empty path inherited a later CA")
	}
	verify(before, true)
	verify(after, false)
	data, err := os.ReadFile(os.Getenv("NEXUS_DEVICE_CA_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	verify(before, false)
	verify(after, true)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	verify(after, false)
}
