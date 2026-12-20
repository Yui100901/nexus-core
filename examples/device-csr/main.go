// Command device-csr submits no network requests. Give its public CSR to
// the provisioning operator to be checked against the physical device.
package main

import (
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"flag"
	"log"
	"net/url"
	"os"

	"nexus-core/deviceidentity"
)

func main() {
	id := flag.Uint("product-id", 0, "Nexus Core product ID")
	device := flag.String("device", "", "device code")
	flag.Parse()
	if *id == 0 || *device == "" || flag.NArg() != 0 {
		log.Fatal("provide -product-id and -device")
	}
	signer, err := deviceidentity.OpenTPM(os.Getenv("NEXUS_TPM_HANDLE"))
	if err != nil {
		log.Fatal(err)
	}
	uri, err := url.Parse(deviceidentity.DeviceURI(*id, *device))
	if err != nil {
		log.Fatal(err)
	}
	raw, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject:            pkix.Name{CommonName: "Nexus Core device"},
		URIs:               []*url.URL{uri},
		SignatureAlgorithm: x509.ECDSAWithSHA256,
	}, signer)
	if err != nil {
		log.Fatal(err)
	}
	if err = pem.Encode(os.Stdout, &pem.Block{Type: "CERTIFICATE REQUEST", Bytes: raw}); err != nil {
		log.Fatal(err)
	}
}
