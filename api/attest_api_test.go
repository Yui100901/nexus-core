package api

import (
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"nexus-core/deviceidentity"
)

func TestSecureDeviceAttestation(t *testing.T) {
	s, _ := secureScenario(t)
	p := secureProfile(t, s, "enable")
	send := secureSocket(t, s)
	root, device := secureSigner(t), secureSigner(t)
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Integration test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	issue := func(template *x509.Certificate, pub any) []byte {
		t.Helper()
		raw, err := x509.CreateCertificate(rand.Reader, template, ca, pub, root)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: raw})
	}
	path := filepath.Join(t.TempDir(), "device-ca.pem")
	if err := os.WriteFile(path, issue(ca, root.Public()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NEXUS_DEVICE_CA_FILE", path)
	uri, err := url.Parse(deviceidentity.DeviceURI(s.productID, "secure-device"))
	if err != nil {
		t.Fatal(err)
	}
	proof := string(issue(&x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "test-device"},
		NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, BasicConstraintsValid: true,
		URIs: []*url.URL{uri}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, device.Public()))
	activate := secureInput(s, "activate")
	secureCall(t, p, device, activate, send, 403)
	activate.Attestation = proof
	secureCall(t, p, secureSigner(t), activate, send, 403)
	data := secureCall(t, p, device, activate, send, 200)
	beat := secureBeat(t, s, p, device, data)
	secureCall(t, p, device, beat, send, 403)
	beat.Attestation = proof
	secureCall(t, p, device, beat, send, 200)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	secureCall(t, p, device, beat, send, 403)
}
