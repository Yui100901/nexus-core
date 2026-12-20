package secureaccess

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

func fixture(t *testing.T) (Keys, Profile, *ecdsa.PrivateKey) {
	t.Helper()
	keys, err := NewKeys()
	if err != nil {
		t.Fatal(err)
	}
	device, err := newPrivate()
	if err != nil {
		t.Fatal(err)
	}
	return keys, keys.Profile(7, "0123456789abcdef0123456789abcdef"), device
}

func jsonBytes(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func open(t *testing.T, keys Keys, p Profile, signer crypto.Signer, req Request) (*Opened, *Pending, []byte) {
	t.Helper()
	b, pending, err := SealRequest(p, signer, req)
	if err != nil {
		t.Fatal(err)
	}
	o, err := OpenRequest(keys, p, b)
	if err != nil {
		t.Fatal(err)
	}
	if o.Request.Op != req.Op || o.Request.AppKey != p.AppKey || o.Request.Token != req.Token || o.Request.Certificate != req.Certificate || o.Request.Grant != req.Grant || o.Request.Attestation != req.Attestation || !bytes.Equal(o.Request.Data, req.Data) {
		t.Fatal("changed request")
	}
	return o, pending, b
}

func result(t *testing.T, o *Opened, code int) []byte {
	t.Helper()
	return jsonBytes(t, map[string]any{"request_id": o.Request.RequestID, "op": o.Request.Op, "code": code, "message": "test", "data": map[string]any{"session_token": "session_private_response", "node_token": "node_private_response"}})
}

func TestSecureAccessRoundTrip(t *testing.T) {
	keys, p, d := fixture(t)
	if string(jsonBytes(t, keys)) != "{}" {
		t.Fatal("serialized application private keys")
	}
	for _, op := range []string{"register", "activate", "heartbeat"} {
		t.Run(op, func(t *testing.T) {
			req := Request{Op: op, Data: json.RawMessage(`{"device_code":"my-private-device","license_key":"my-private-key"}`), Token: "session_private", Grant: "recovery_private", Certificate: "credential_private", Attestation: "attestation_private"}
			o, pending, b := open(t, keys, p, d, req)
			if o.DevicePublic != PublicKey(&d.PublicKey) || !idPattern.MatchString(o.Request.RequestID) || !fresh(o.Request.IssuedAt) {
				t.Fatal("invalid verified metadata")
			}
			reply := result(t, o, 200)
			wire, err := o.SealResponse(reply)
			if err != nil {
				t.Fatal(err)
			}
			for _, data := range [][]byte{b, wire} {
				if bytes.Contains(data, []byte("private")) || bytes.Contains(data, []byte(o.DevicePublic)) {
					t.Fatal("exposed inner field")
				}
				var e Envelope
				if !decode(data, &e) || e.AppKey != p.AppKey || e.Op != "secure" || e.RequestID != o.Request.RequestID || strings.Count(e.Sealed, ".") != 4 {
					t.Fatal("invalid routing envelope")
				}
			}
			v, err := pending.OpenResponse(wire)
			if err != nil || !bytes.Equal(reply, v) {
				t.Fatal("invalid response")
			}
			if _, err := pending.OpenResponse(wire); err == nil {
				t.Fatal("accepted duplicate response")
			}
		})
	}
}

func TestCertificateScope(t *testing.T) {
	keys, p, d := fixture(t)
	c := Certificate{ProductID: p.ProductID, NodeID: 2, LicenseID: 3, Serial: "1", AppKey: p.AppKey, DevicePublic: PublicKey(&d.PublicKey)}
	raw, err := SignCertificate(keys, c)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := VerifyCertificate(p, raw); err != nil || got != c {
		t.Fatal("certificate did not survive serialization")
	}
	other, _, _ := fixture(t)
	for _, q := range []Profile{keys.Profile(17, p.AppKey), keys.Profile(7, strings.Repeat("f", 32)), other.Profile(7, p.AppKey)} {
		if _, err := VerifyCertificate(q, raw); err == nil {
			t.Fatal("wrong product or key accepted")
		}
	}
	wrongType, err := sign(keys.Signing, responseType, c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyCertificate(p, wrongType); err == nil {
		t.Fatal("wrong certificate type accepted")
	}
	c.Serial = ""
	if _, err := SignCertificate(keys, c); err == nil {
		t.Fatal("missing serial accepted")
	}
}

type opaqueDevice struct {
	crypto.Signer
	trailing bool
}

func (o opaqueDevice) Sign(random io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	b, err := o.Signer.Sign(random, digest, opts)
	if o.trailing {
		return append(b, 0), err
	}
	return b, err
}

func TestOpaqueDeviceSigner(t *testing.T) {
	keys, p, d := fixture(t)
	req := Request{Op: "heartbeat", Data: json.RawMessage("{}")}
	open(t, keys, p, opaqueDevice{d, false}, req)
	wrong, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []crypto.Signer{wrong, opaqueDevice{d, true}, keys.Signing, keys.Encryption, nil, (*ecdsa.PrivateKey)(nil)} {
		if _, _, err := SealRequest(p, key, req); err == nil {
			t.Fatal("bad signer accepted")
		}
	}
	p.SigningKey = p.EncryptionKey
	if _, _, err := SealRequest(p, d, req); err == nil {
		t.Fatal("same key for both roles")
	}
}

func TestSecureRoutingAndFreshness(t *testing.T) {
	keys, p, d := fixture(t)
	req := Request{Op: "heartbeat", Data: json.RawMessage("{}")}
	o, _, b := open(t, keys, p, d, req)
	var e Envelope
	if err := json.Unmarshal(b, &e); err != nil {
		t.Fatal(err)
	}
	invalid := func(raw []byte) {
		t.Helper()
		if _, err := OpenRequest(keys, p, raw); err != ErrInvalid {
			t.Fatalf("expected uniform rejection, got %v", err)
		}
	}
	invalid(append(b, '{'))
	invalid(bytes.Repeat([]byte(" "), MaxFrame+1))
	invalid(bytes.Replace(b, []byte(`"op":"secure"`), []byte(`"op":"register"`), 1))
	invalid(bytes.Replace(b, []byte(o.Request.RequestID), []byte(strings.Repeat("f", 32)), 1))
	invalid(bytes.Replace(b, []byte(p.AppKey), []byte(strings.Repeat("b", 32)), 1))
	invalid(bytes.Replace(b, []byte(`"sealed":`), []byte(`"license_key":"raw","sealed":`), 1))
	invalid(b[:len(b)-12])
	if _, err := OpenRequest(keys, keys.Profile(1, p.AppKey), b); err == nil {
		t.Fatal("changed product accepted")
	}
	if _, err := OpenRequest(keys, p, result(t, o, 200)); err == nil {
		t.Fatal("plain response accepted as request")
	}
	signed, err := decrypt(keys.Encryption, e)
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := jose.NewEncrypter(jose.A256GCM, jose.Recipient{Algorithm: jose.ECDH_ES, Key: &keys.Encryption.PublicKey}, &jose.EncrypterOptions{Compression: jose.DEFLATE})
	if err != nil {
		t.Fatal(err)
	}
	j, err := compressed.Encrypt([]byte(signed))
	if err != nil {
		t.Fatal(err)
	}
	e.Sealed, err = j.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	invalid(jsonBytes(t, e))
	v := proof{Request: o.Request, ProductID: p.ProductID, DevicePublic: o.DevicePublic, ReplyKey: PublicKey(o.replyKey)}
	for _, offset := range []int64{-3600, 3600} {
		v.IssuedAt = time.Now().Unix() + offset
		s, err := sign(d, requestType, v)
		if err != nil {
			t.Fatal(err)
		}
		wire, err := encrypt(&keys.Encryption.PublicKey, v.RequestID, p.AppKey, s)
		if err != nil {
			t.Fatal(err)
		}
		invalid(wire)
	}
	req.Data = json.RawMessage(`{"device_code":"` + strings.Repeat("x", 11000) + `"}`)
	if _, _, err := SealRequest(p, d, req); err == nil {
		t.Fatal("oversize envelope accepted")
	}
}

func TestResponseBoundToOneRequest(t *testing.T) {
	keys, p, d := fixture(t)
	req := Request{Op: "heartbeat", Data: json.RawMessage("{}")}
	o, pending, _ := open(t, keys, p, d, req)
	other, _, _ := open(t, keys, p, d, req)
	if other.Request.RequestID == o.Request.RequestID || other.replyKey.Equal(o.replyKey) {
		t.Fatal("routing ID or reply key reused")
	}
	if _, err := o.SealResponse(result(t, other, 200)); err == nil {
		t.Fatal("inconsistent response correlation")
	}
	if _, err := pending.OpenResponse(result(t, o, 200)); err == nil {
		t.Fatal("accepted an unsigned reply")
	}
	reply := result(t, o, 403)
	for _, mutate := range []func(*Opened){
		func(v *Opened) { v.hash = other.hash },
		func(v *Opened) { v.signing = d },
		func(v *Opened) { v.replyKey = other.replyKey },
	} {
		wrong := *o
		mutate(&wrong)
		b, err := wrong.SealResponse(reply)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pending.OpenResponse(b); err == nil {
			t.Fatal("accepted unrelated response")
		}
	}
	b, err := o.SealResponse(reply)
	if err != nil {
		t.Fatal(err)
	}
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if v, err := pending.OpenResponse(b); err == nil && bytes.Equal(v, reply) {
				accepted.Add(1)
			}
		}()
	}
	wg.Wait()
	if accepted.Load() != 1 {
		t.Fatal("signed business rejection did not complete exactly once")
	}
}
