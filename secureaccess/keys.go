// Package secureaccess signs and encrypts Nexus Core messages independently
// of the transport. Callers still need TLS, a trusted Profile and server-side
// authorization, certificate revocation and replay checks.
package secureaccess

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"regexp"

	jose "github.com/go-jose/go-jose/v4"
)

// Profile is public and must be provisioned through a trusted channel.
type Profile struct {
	ProductID     uint   `json:"product_id"`
	AppKey        string `json:"app_key"`
	SigningKey    string `json:"signing_key"`
	EncryptionKey string `json:"encryption_key"`
}

// Keys are application-specific and never leave the server.
type Keys struct {
	Signing    *ecdsa.PrivateKey `json:"-"`
	Encryption *ecdsa.PrivateKey `json:"-"`
}

func newPrivate() (*ecdsa.PrivateKey, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }

// NewKeys generates an independent signing and encryption key for one product.
func NewKeys() (Keys, error) {
	s, err := newPrivate()
	if err != nil {
		return Keys{}, err
	}
	e, err := newPrivate()
	if err != nil {
		return Keys{}, err
	}
	return Keys{Signing: s, Encryption: e}, nil
}

// Profile returns the public settings to distribute to that product's clients.
func (k Keys) Profile(productID uint, appKey string) Profile {
	if k.Signing == nil || k.Encryption == nil {
		return Profile{}
	}
	return Profile{
		ProductID:     productID,
		AppKey:        appKey,
		SigningKey:    PublicKey(&k.Signing.PublicKey),
		EncryptionKey: PublicKey(&k.Encryption.PublicKey),
	}
}

// PublicKey returns the canonical base64url DER SubjectPublicKeyInfo, or ""
// if the caller did not provide a valid P-256 key.
func PublicKey(pub *ecdsa.PublicKey) string {
	if pub == nil || pub.Curve != elliptic.P256() || pub.X == nil || pub.Y == nil {
		return ""
	}
	b, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

var (
	// ErrInvalid deliberately omits message content and cryptographic details.
	ErrInvalid = errors.New("invalid secure access message")
	idPattern  = regexp.MustCompile("^[0-9a-f]{32}$")
)

// Canonical DER header for id-ecPublicKey, named curve prime256v1 and a
// 65-byte uncompressed SEC 1 point. Check the exact representation before
// x509 validates the point instead of serializing a second time after parsing.
const p256SPKI = "\x30\x59\x30\x13\x06\x07\x2a\x86\x48\xce\x3d\x02\x01" +
	"\x06\x08\x2a\x86\x48\xce\x3d\x03\x01\x07\x03\x42\x00"

func parsePublic(encoded string) (*ecdsa.PublicKey, error) {
	// A P-256 SubjectPublicKeyInfo is 91 bytes.
	if len(encoded) != 122 {
		return nil, ErrInvalid
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(encoded)
	if err != nil || len(b) != 91 || string(b[:len(p256SPKI)]) != p256SPKI {
		return nil, ErrInvalid
	}
	k, err := x509.ParsePKIXPublicKey(b)
	p, ok := k.(*ecdsa.PublicKey)
	if err != nil || !ok || p.Curve != elliptic.P256() {
		return nil, ErrInvalid
	}
	return p, nil
}

func (p Profile) valid() bool {
	return p.ProductID != 0 && idPattern.MatchString(p.AppKey) && p.SigningKey != "" && p.EncryptionKey != "" && p.SigningKey != p.EncryptionKey
}

// signerAdapter lets TPM and similar crypto.Signer implementations sign the
// JOSE input. Go ECDSA signers return DER, while ES256 uses fixed-width R||S.
type signerAdapter struct{ signer crypto.Signer }

func (s signerAdapter) Public() *jose.JSONWebKey        { return &jose.JSONWebKey{Key: s.signer.Public()} }
func (s signerAdapter) Algs() []jose.SignatureAlgorithm { return []jose.SignatureAlgorithm{jose.ES256} }
func (s signerAdapter) SignPayload(input []byte, alg jose.SignatureAlgorithm) ([]byte, error) {
	if alg != jose.ES256 {
		return nil, ErrInvalid
	}
	digest := sha256.Sum256(input)
	der, err := s.signer.Sign(rand.Reader, digest[:], crypto.SHA256)
	if err != nil {
		return nil, err
	}
	// VerifyASN1 also rejects non-canonical DER and trailing components.
	pub, ok := s.signer.Public().(*ecdsa.PublicKey)
	if !ok || pub == nil || !ecdsa.VerifyASN1(pub, digest[:], der) {
		return nil, ErrInvalid
	}
	var parts struct{ R, S *big.Int }
	tail, err := asn1.Unmarshal(der, &parts)
	if err != nil || len(tail) != 0 || parts.R.BitLen() > 256 || parts.S.BitLen() > 256 {
		return nil, ErrInvalid
	}
	b := make([]byte, 64)
	parts.R.FillBytes(b[:32])
	parts.S.FillBytes(b[32:])
	return b, nil
}

const (
	certificateType = "nexus-device-v1"
	requestType     = "nexus-request-v1"
	responseType    = "nexus-response-v1"
)

func sign(key crypto.Signer, typ string, v any) (string, error) {
	payload, err := json.Marshal(v)
	if err != nil || len(payload) > MaxFrame {
		return "", ErrInvalid
	}
	opts := new(jose.SignerOptions).WithType(jose.ContentType(typ))
	var signingKey any = key
	if _, ok := key.(*ecdsa.PrivateKey); !ok {
		signingKey = signerAdapter{key}
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: signingKey}, opts)
	if err != nil {
		return "", err
	}
	obj, err := signer.Sign(payload)
	if err != nil {
		return "", err
	}
	if typ == compactRequestType || typ == compactResponseType {
		// RFC 7515 Appendix F. Both parts remain inside the same JWE.
		detached, err := obj.DetachedCompactSerialize()
		if err != nil {
			return "", err
		}
		return detached + "\n" + string(payload), nil
	}
	return obj.CompactSerialize()
}

func parseSigned(s, typ string) (*jose.JSONWebSignature, error) {
	if len(s) > MaxFrame {
		return nil, ErrInvalid
	}
	j, err := jose.ParseSignedCompact(s, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil || len(j.Signatures) != 1 || j.Signatures[0].Protected.ExtraHeaders[jose.HeaderType] != typ {
		return nil, ErrInvalid
	}
	return j, nil
}

// Certificate binds one specific device signing key to one enrollment.
// The server checks the current serial, binding and subscription on each use.
type Certificate struct {
	ProductID    uint   `json:"product_id"`
	NodeID       uint   `json:"node_id"`
	LicenseID    uint   `json:"license_id"`
	AppKey       string `json:"app_key"`
	DevicePublic string `json:"device_public"`
	Serial       string `json:"serial"`
}

func (c Certificate) verifiedPublic() (*ecdsa.PublicKey, error) {
	if c.ProductID == 0 || c.NodeID == 0 || c.LicenseID == 0 ||
		!idPattern.MatchString(c.AppKey) || c.Serial == "" || len(c.Serial) > 128 {
		return nil, ErrInvalid
	}
	return parsePublic(c.DevicePublic)
}

// SignCertificate signs a validated enrollment using the application signing key.
func SignCertificate(keys Keys, c Certificate) (string, error) {
	if _, err := c.verifiedPublic(); err != nil || !keys.Profile(c.ProductID, c.AppKey).valid() {
		return "", ErrInvalid
	}
	return sign(keys.Signing, certificateType, c)
}

// VerifyCertificate verifies the signature and the application identity. It does
// not consult the current server-side serial or the subscription's expiration.
func VerifyCertificate(p Profile, raw string) (Certificate, error) {
	k, err := parsePublic(p.SigningKey)
	if err != nil || !p.valid() {
		return Certificate{}, ErrInvalid
	}
	c, _, err := verifyCertificate(p, k, raw)
	return c, err
}

// The caller must establish that signing is the signing key of the profile.
func verifyCertificate(p Profile, signing *ecdsa.PublicKey, raw string) (Certificate, *ecdsa.PublicKey, error) {
	j, err := parseSigned(raw, certificateType)
	if err != nil {
		return Certificate{}, nil, ErrInvalid
	}
	b, err := j.Verify(signing)
	var c Certificate
	if err != nil || !decode(b, &c) || c.ProductID != p.ProductID || c.AppKey != p.AppKey {
		return Certificate{}, nil, ErrInvalid
	}
	device, err := c.verifiedPublic()
	if err != nil {
		return Certificate{}, nil, ErrInvalid
	}
	return c, device, nil
}
