package secureaccess

import (
	"crypto"
	"strings"

	jose "github.com/go-jose/go-jose/v4"
)

const (
	compactRequestType  = "nexus-request-v2"
	compactResponseType = "nexus-response-v2"
)

// SealCompactRequest opts into the v2 format. The peer must support this
// format. Do not retry a failed request with a different protocol.
func SealCompactRequest(p Profile, signer crypto.Signer, req Request) ([]byte, *Pending, error) {
	return sealRequest(p, signer, req, true)
}

// v2 encloses the detached JWS, LF, and its original JSON payload in one JWE.
// The authenticated typ distinguishes requests and responses and pins the
// version. No whitespace folding, decompression or JSON re-encoding.
func parseMessage(s string, compact bool, v1, v2 string) (*jose.JSONWebSignature, error) {
	if !compact {
		return parseSigned(s, v1)
	}
	head, body, found := strings.Cut(s, "\n")
	if !found || len(s) > MaxFrame || len(body) == 0 || strings.ContainsAny(head, " \r\t") {
		return nil, ErrInvalid
	}
	j, err := jose.ParseDetached(head, []byte(body), []jose.SignatureAlgorithm{jose.ES256})
	if err != nil || len(j.Signatures) != 1 || j.Signatures[0].Protected.ExtraHeaders[jose.HeaderType] != v2 {
		return nil, ErrInvalid
	}
	return j, nil
}

// verifiedCredential is valid only for this OpenRequest, never for other
// requests. Revocation, binding, enrollment and session checks remain live.
type verifiedCredential struct {
	profile Profile
	raw     string
	cert    Certificate
}

// VerifyCertificate verifies the full device credential for this request.
// v2 checks the certificate while selecting the device verification key.
// Reject attempts to reuse that check with a different credential or profile.
func (o *Opened) VerifyCertificate(p Profile) (Certificate, error) {
	if o == nil || o.Request.Certificate == "" {
		return Certificate{}, ErrInvalid
	}
	if check := o.verified; check != nil {
		if p != check.profile || o.Request.Certificate != check.raw || o.DevicePublic != check.cert.DevicePublic {
			return Certificate{}, ErrInvalid
		}
		return check.cert, nil
	}
	cert, err := VerifyCertificate(p, o.Request.Certificate)
	if err != nil || cert.DevicePublic != o.DevicePublic {
		return Certificate{}, ErrInvalid
	}
	return cert, nil
}
