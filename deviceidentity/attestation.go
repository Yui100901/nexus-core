// Package deviceidentity provides an optional provisioning-CA policy and a
// crypto.Signer for persistent TPM 2.0 device keys.
package deviceidentity

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

const maxPEM = 16 << 10

var (
	errCA    = errors.New("invalid NEXUS_DEVICE_CA_FILE")
	errProof = errors.New("invalid device attestation")
)

// DeviceURI is the exact URI SAN that a trusted provisioner must authorize.
// Hash the device code as-is so reserved URI characters need no escaping.
func DeviceURI(productID uint, deviceCode string) string {
	return fmt.Sprintf("urn:nexus-core:device:%d:%x", productID, sha256.Sum256([]byte(deviceCode)))
}

func singleCertificate(data []byte) (*x509.Certificate, error) {
	data = bytes.TrimSpace(data)
	if len(data) > maxPEM || !bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) || bytes.Count(data, []byte("-----BEGIN ")) != 1 {
		return nil, errProof
	}
	b, rest := pem.Decode(data)
	if b == nil || b.Type != "CERTIFICATE" || len(b.Headers) != 0 || len(rest) != 0 {
		return nil, errProof
	}
	return x509.ParseCertificate(b.Bytes)
}

// Policy fixes whether attestation is required and which local CA file is
// authoritative. Re-read that file on each verification for rotation and
// revocation. The zero value leaves the optional requirement disabled.
type Policy struct {
	path    string
	enabled bool
}

// PolicyFromEnv preserves the distinction between an unset and empty path.
// Validate the returned policy before opening a production listener.
func PolicyFromEnv() Policy {
	path, enabled := os.LookupEnv("NEXUS_DEVICE_CA_FILE")
	return Policy{path: path, enabled: enabled}
}

// A configured but empty or unavailable trust anchor must never disable policy.
func (p Policy) anchor() (*x509.Certificate, error) {
	if !p.enabled {
		return nil, nil
	}
	f, err := os.Open(p.path)
	if err != nil {
		return nil, errCA
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxPEM {
		return nil, errCA
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPEM+1))
	if err != nil || len(data) > maxPEM {
		return nil, errCA
	}
	c, err := singleCertificate(data)
	now := time.Now()
	if err != nil || !c.IsCA || !c.BasicConstraintsValid || c.KeyUsage&x509.KeyUsageCertSign == 0 ||
		now.Before(c.NotBefore) || !now.Before(c.NotAfter) || !bytes.Equal(c.RawSubject, c.RawIssuer) ||
		c.CheckSignatureFrom(c) != nil || len(c.UnhandledCriticalExtensions) != 0 {
		return nil, errCA
	}
	return c, nil
}

// ValidateConfig checks the configured trust anchor before listening.
func ValidateConfig() error {
	return PolicyFromEnv().ValidateConfig()
}

// ValidateConfig checks the selected trust anchor before listening.
func (p Policy) ValidateConfig() error {
	_, err := p.anchor()
	return err
}

// Verify authenticates an operator-issued attestation for the signing key of
// an already signature-verified request. It does not by itself prove custody of
// the key or inspect the client's hardware. Never use public web PKI roots.
func Verify(attestation, public string, productID uint, deviceCode string) error {
	_, err := VerifyWithDeadline(attestation, public, productID, deviceCode)
	return err
}

// VerifyWithDeadline also returns the earliest expiry of the authenticated
// device certificate chain. A zero deadline with no error means no CA policy.
func VerifyWithDeadline(attestation, public string, productID uint, deviceCode string) (time.Time, error) {
	return PolicyFromEnv().VerifyWithDeadline(attestation, public, productID, deviceCode)
}

// VerifyWithDeadline checks attestation against the current contents of the
// selected CA file and returns the earliest authenticated chain expiry.
func (p Policy) VerifyWithDeadline(attestation, public string, productID uint, deviceCode string) (time.Time, error) {
	root, err := p.anchor()
	if err != nil || root == nil {
		return time.Time{}, err
	}
	if len(attestation) > maxPEM || productID == 0 || deviceCode == "" {
		return time.Time{}, errProof
	}
	c, err := singleCertificate([]byte(attestation))
	if err != nil || c.IsCA || !c.BasicConstraintsValid || c.KeyUsage != x509.KeyUsageDigitalSignature ||
		len(c.ExtKeyUsage) != 1 || c.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth || len(c.UnknownExtKeyUsage) != 0 ||
		len(c.URIs) != 1 || c.URIs[0].String() != DeviceURI(productID, deviceCode) ||
		base64.RawURLEncoding.EncodeToString(c.RawSubjectPublicKeyInfo) != public {
		return time.Time{}, errProof
	}
	key, ok := c.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		return time.Time{}, errProof
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	if _, err = c.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return time.Time{}, errProof
	}
	if root.NotAfter.Before(c.NotAfter) {
		return root.NotAfter, nil
	}
	return c.NotAfter, nil
}
