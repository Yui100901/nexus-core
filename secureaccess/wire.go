package secureaccess

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	jose "github.com/go-jose/go-jose/v4"
)

// MaxFrame is the maximum number of bytes in the outer JSON envelope.
const MaxFrame = 16 << 10

// ClockSkewSeconds bounds clock drift in either direction.
const ClockSkewSeconds = 90

var operation = regexp.MustCompile("^[a-z_]{1,32}$")

// Envelope contains only routing information and a compact JWE.
type Envelope struct {
	RequestID string `json:"request_id"`
	Op        string `json:"op"`
	AppKey    string `json:"app_key"`
	Sealed    string `json:"sealed"`
}

// Request carries an operation and the JSON body accepted by the access service.
// SealRequest sets RequestID, AppKey and IssuedAt.
type Request struct {
	RequestID   string          `json:"request_id"`
	AppKey      string          `json:"app_key"`
	Op          string          `json:"op"`
	Token       string          `json:"token,omitempty"`
	Certificate string          `json:"certificate,omitempty"`
	Grant       string          `json:"grant,omitempty"`
	Attestation string          `json:"attestation,omitempty"`
	IssuedAt    int64           `json:"issued_at"`
	Data        json.RawMessage `json:"data"`
}

type proof struct {
	Request
	ProductID    uint   `json:"product_id"`
	DevicePublic string `json:"device_public,omitempty"`
	ReplyKey     string `json:"reply_key"`
}

type receipt struct {
	RequestID   string          `json:"request_id"`
	AppKey      string          `json:"app_key"`
	Op          string          `json:"op"`
	RequestHash string          `json:"request_hash"`
	IssuedAt    int64           `json:"issued_at"`
	Reply       json.RawMessage `json:"reply"`
}

// Pending retains the ephemeral reply key for exactly one authenticated response.
type Pending struct {
	id, appKey, op, hash string
	issued               int64
	verify               *ecdsa.PublicKey
	replyKey             *ecdsa.PrivateKey
	compact              bool
	used                 atomic.Bool
}

// Opened proves possession of DevicePublic, not authorization. Before granting
// access, check the current binding and atomically claim the request ID.
type Opened struct {
	Request      Request
	DevicePublic string
	signing      *ecdsa.PrivateKey
	replyKey     *ecdsa.PublicKey
	hash         string
	compact      bool
	verified     *verifiedCredential
}

func decode(b []byte, v any) bool {
	if len(b) > MaxFrame || !utf8.Valid(b) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode(v) == nil && d.Decode(new(any)) == io.EOF
}

func fresh(issued int64) bool {
	now := time.Now().Unix()
	return issued >= now-ClockSkewSeconds && issued <= now+ClockSkewSeconds
}

func digest(jws string) string {
	b := sha256.Sum256([]byte(jws))
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func encrypt(pub *ecdsa.PublicKey, id, appKey, jws string) ([]byte, error) {
	enc, err := jose.NewEncrypter(jose.A256GCM, jose.Recipient{Algorithm: jose.ECDH_ES, Key: pub}, nil)
	if err != nil {
		return nil, err
	}
	obj, err := enc.Encrypt([]byte(jws))
	if err != nil {
		return nil, err
	}
	compact, err := obj.CompactSerialize()
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(Envelope{RequestID: id, Op: "secure", AppKey: appKey, Sealed: compact})
	if err != nil || len(raw) > MaxFrame {
		return nil, ErrInvalid
	}
	return raw, nil
}

func decrypt(k *ecdsa.PrivateKey, e Envelope) (string, error) {
	j, err := jose.ParseEncryptedCompact(e.Sealed, []jose.KeyAlgorithm{jose.ECDH_ES}, []jose.ContentEncryption{jose.A256GCM})
	if err != nil {
		return "", ErrInvalid
	}
	if _, compressed := j.Header.ExtraHeaders["zip"]; compressed {
		return "", ErrInvalid
	}
	payload, err := j.Decrypt(k)
	if err != nil || len(payload) > MaxFrame {
		return "", ErrInvalid
	}
	return string(payload), nil
}

// SealRequest generates its own ID, timestamp and ephemeral response key. The
// device private key never has to be exported by its signer.
func SealRequest(p Profile, signer crypto.Signer, req Request) ([]byte, *Pending, error) {
	return sealRequest(p, signer, req, false)
}

func sealRequest(p Profile, signer crypto.Signer, req Request, compact bool) ([]byte, *Pending, error) {
	if !p.valid() || signer == nil || !operation.MatchString(req.Op) ||
		len(req.Data) == 0 || len(req.Data) > MaxFrame {
		return nil, nil, ErrInvalid
	}
	if key, ok := signer.(*ecdsa.PrivateKey); ok && key == nil {
		return nil, nil, ErrInvalid
	}
	verify, err := parsePublic(p.SigningKey)
	if err != nil {
		return nil, nil, err
	}
	recipient, err := parsePublic(p.EncryptionKey)
	if err != nil {
		return nil, nil, err
	}
	device, _ := signer.Public().(*ecdsa.PublicKey)
	pub := PublicKey(device)
	if pub == "" || pub == p.SigningKey || pub == p.EncryptionKey {
		return nil, nil, ErrInvalid
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, nil, err
	}
	replyKey, err := newPrivate()
	if err != nil {
		return nil, nil, err
	}
	req.RequestID = hex.EncodeToString(nonce[:])
	req.IssuedAt = time.Now().Unix()
	req.AppKey = p.AppKey
	typ := requestType
	if compact {
		typ = compactRequestType
		if req.Certificate != "" {
			pub = "" // The verified certificate already contains the signing key.
		}
	}
	signed, err := sign(signer, typ, proof{
		Request: req, ProductID: p.ProductID,
		DevicePublic: pub, ReplyKey: PublicKey(&replyKey.PublicKey),
	})
	if err != nil {
		return nil, nil, err
	}
	raw, err := encrypt(recipient, req.RequestID, p.AppKey, signed)
	if err != nil {
		return nil, nil, err
	}
	return raw, &Pending{
		id: req.RequestID, appKey: p.AppKey, op: req.Op, hash: digest(signed),
		issued: req.IssuedAt, verify: verify, replyKey: replyKey, compact: compact,
	}, nil
}

// OpenRequest verifies the signed request, profile, routing fields and freshness.
// Its caller is responsible for replay protection across transports and instances.
func OpenRequest(keys Keys, p Profile, raw []byte) (*Opened, error) {
	var e Envelope
	if !p.valid() || p != keys.Profile(p.ProductID, p.AppKey) ||
		!decode(raw, &e) || !idPattern.MatchString(e.RequestID) ||
		e.Op != "secure" || e.AppKey != p.AppKey {
		return nil, ErrInvalid
	}
	signed, err := decrypt(keys.Encryption, e)
	if err != nil {
		return nil, ErrInvalid
	}
	compact := strings.Contains(signed, "\n")
	j, err := parseMessage(signed, compact, requestType, compactRequestType)
	if err != nil {
		return nil, ErrInvalid
	}
	// Parse once to locate the verification key. The parsed fields remain
	// untrusted until the signature over exactly these bytes is verified.
	untrusted := j.UnsafePayloadWithoutVerification()
	var v proof
	if !decode(untrusted, &v) {
		return nil, ErrInvalid
	}
	var device *ecdsa.PublicKey
	var verified *verifiedCredential
	if compact && v.Certificate != "" {
		if v.DevicePublic != "" {
			return nil, ErrInvalid
		}
		c, pub, err := verifyCertificate(p, &keys.Signing.PublicKey, v.Certificate)
		if err != nil {
			return nil, ErrInvalid
		}
		verified = &verifiedCredential{profile: p, raw: v.Certificate, cert: c}
		device = pub
		v.DevicePublic = c.DevicePublic
	} else {
		device, err = parsePublic(v.DevicePublic)
		if err != nil {
			return nil, ErrInvalid
		}
	}
	payload, err := j.Verify(device)
	if err != nil || !bytes.Equal(payload, untrusted) ||
		v.DevicePublic == p.SigningKey || v.DevicePublic == p.EncryptionKey || v.DevicePublic == v.ReplyKey ||
		v.RequestID != e.RequestID || v.AppKey != p.AppKey || v.ProductID != p.ProductID ||
		!operation.MatchString(v.Op) || !fresh(v.IssuedAt) {
		return nil, ErrInvalid
	}
	replyKey, err := parsePublic(v.ReplyKey)
	if err != nil {
		return nil, ErrInvalid
	}
	return &Opened{
		Request: v.Request, DevicePublic: v.DevicePublic,
		signing: keys.Signing, replyKey: replyKey, hash: digest(signed), compact: compact, verified: verified,
	}, nil
}

// Require the business result to agree with the signed routing fields as well.
func matchesReply(raw []byte, id, operation string) bool {
	var result struct {
		RequestID string `json:"request_id"`
		Op        string `json:"op"`
		Code      int    `json:"code"`
	}
	return len(raw) <= MaxFrame && json.Unmarshal(raw, &result) == nil &&
		result.RequestID == id && result.Op == operation && result.Code >= 100 && result.Code <= 599
}

// SealResponse signs the result and encrypts it for the original sender.
func (o *Opened) SealResponse(raw []byte) ([]byte, error) {
	if o == nil || o.signing == nil || !fresh(o.Request.IssuedAt) ||
		!matchesReply(raw, o.Request.RequestID, o.Request.Op) {
		return nil, ErrInvalid
	}
	typ := responseType
	if o.compact {
		typ = compactResponseType
	}
	signed, err := sign(o.signing, typ, receipt{
		RequestID: o.Request.RequestID, AppKey: o.Request.AppKey, Op: o.Request.Op,
		IssuedAt: time.Now().Unix(), RequestHash: o.hash, Reply: raw,
	})
	if err != nil {
		return nil, err
	}
	return encrypt(o.replyKey, o.Request.RequestID, o.Request.AppKey, signed)
}

// OpenResponse accepts only the first authenticated response to this request.
// Callers must still check the business result and the data of a successful grant.
func (p *Pending) OpenResponse(raw []byte) ([]byte, error) {
	var e Envelope
	if p == nil || p.replyKey == nil || p.used.Load() || !fresh(p.issued) ||
		!decode(raw, &e) || e.Op != "secure" || e.RequestID != p.id || e.AppKey != p.appKey {
		return nil, ErrInvalid
	}
	signed, err := decrypt(p.replyKey, e)
	if err != nil {
		return nil, ErrInvalid
	}
	j, err := parseMessage(signed, p.compact, responseType, compactResponseType)
	if err != nil {
		return nil, ErrInvalid
	}
	payload, err := j.Verify(p.verify)
	var r receipt
	if err != nil || !decode(payload, &r) || !fresh(r.IssuedAt) ||
		r.RequestID != p.id || r.AppKey != p.appKey || r.Op != p.op ||
		r.RequestHash != p.hash || !matchesReply(r.Reply, p.id, p.op) ||
		!p.used.CompareAndSwap(false, true) {
		return nil, ErrInvalid
	}
	return r.Reply, nil
}
