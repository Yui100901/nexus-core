package secureaccess

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestCanonicalP256(t *testing.T) {
	_, _, key := fixture(t)
	pk := &key.PublicKey
	der, err := x509.MarshalPKIXPublicKey(pk)
	if err != nil {
		t.Fatal(err)
	}
	encode := base64.RawURLEncoding.EncodeToString
	got, err := parsePublic(encode(der))
	if err != nil || !got.Equal(pk) || encode(der) != PublicKey(pk) {
		t.Fatal("SPKI roundtrip failed")
	}
	badPrefix := bytes.Clone(der)
	badPrefix[len(p256SPKI)-1] = 1
	wrongPoint := bytes.Clone(der)
	clear(wrongPoint[len(p256SPKI)+1:])
	for _, raw := range []string{encode(badPrefix), encode(wrongPoint), encode(der[1:]), encode(der) + "=", encode(der)[:120] + "\r\n"} {
		if _, err := parsePublic(raw); err != ErrInvalid {
			t.Fatal("accepted invalid public key")
		}
	}
}

func TestCompactDelivery(t *testing.T) {
	keys, p, d := fixture(t)
	cert := Certificate{ProductID: p.ProductID, AppKey: p.AppKey, NodeID: 2, LicenseID: 3, Serial: "serial", DevicePublic: PublicKey(&d.PublicKey)}
	credential, err := SignCertificate(keys, cert)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"activate", "register", "resume", "heartbeat"} {
		t.Run(op, func(t *testing.T) {
			req := Request{Op: op, Attestation: "private-attestation", Data: json.RawMessage(`{"device_code":"private-identity","product_id":7,"version_code":"1.2.3"}`)}
			if op == "resume" || op == "heartbeat" {
				req.Certificate = credential
				req.Token = "session_private"
			} else {
				req.Grant = "grant_private"
			}
			signer := opaqueDevice{d, false}
			raw, pending, err := SealCompactRequest(p, signer, req)
			if err != nil {
				t.Fatal(err)
			}
			var e Envelope
			if !decode(raw, &e) || e.Op != "secure" || bytes.Contains(raw, []byte("private")) {
				t.Fatal("invalid encrypted frame")
			}
			signed, err := decrypt(keys.Encryption, e)
			if err != nil {
				t.Fatal(err)
			}
			header, body, ok := strings.Cut(signed, "\n")
			if !ok || !strings.Contains(header, "..") || strings.Contains(body, `"device_public"`) != (req.Certificate == "") {
				t.Fatal("expected detached JWS and exactly one source for device key")
			}
			o, err := OpenRequest(keys, p, raw)
			if err != nil {
				t.Fatal(err)
			}
			r := o.Request
			if r.Op != op || r.Token != req.Token || r.Grant != req.Grant || r.Certificate != req.Certificate || r.Attestation != req.Attestation || !bytes.Equal(r.Data, req.Data) || o.DevicePublic != cert.DevicePublic || !o.compact || !pending.compact {
				t.Fatal("signed request changed")
			}
			if req.Certificate != "" {
				if got, err := o.VerifyCertificate(p); err != nil || got != cert {
					t.Fatal("device credential mismatch")
				}
			} else if _, err := o.VerifyCertificate(p); err == nil {
				t.Fatal("missing certificate accepted")
			}
			answer := result(t, o, 403)
			reply, err := o.SealResponse(answer)
			if err != nil {
				t.Fatal(err)
			}
			legacy, _, err := SealRequest(p, d, req)
			if err != nil {
				t.Fatal(err)
			}
			other, err := OpenRequest(keys, p, legacy)
			if err != nil {
				t.Fatal(err)
			}
			legacyAnswer, err := other.SealResponse(result(t, other, 403))
			if err != nil {
				t.Fatal(err)
			}
			if len(raw)+len(reply) >= len(legacy)+len(legacyAnswer) {
				t.Fatal("compact encoding did not save bytes")
			}
			if req.Certificate != "" {
				if got, err := other.VerifyCertificate(p); err != nil || got != cert {
					t.Fatal("v1 credential mismatch")
				}
			}
			// All other fields, request hash and keys are valid. Only typ and
			// the serialization change. Refuse an authenticated version swap.
			wrong := *o
			wrong.compact = false
			unsupported, err := wrong.SealResponse(answer)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pending.OpenResponse(unsupported); err == nil {
				t.Fatal("accepted a v1 reply for a v2 request")
			}
			received, err := pending.OpenResponse(reply)
			if err != nil || !bytes.Equal(received, answer) {
				t.Fatal("did not receive the authenticated error")
			}
			if _, err := pending.OpenResponse(reply); err == nil {
				t.Fatal("reused reply")
			}
		})
	}
}

func TestCompactCredentialBinding(t *testing.T) {
	keys, p, d := fixture(t)
	_, _, other := fixture(t)
	cert := Certificate{ProductID: p.ProductID, AppKey: p.AppKey, NodeID: 2, LicenseID: 3, Serial: "original", DevicePublic: PublicKey(&d.PublicKey)}
	credential, err := SignCertificate(keys, cert)
	if err != nil {
		t.Fatal(err)
	}
	req := Request{Op: "heartbeat", Token: "session_private", Certificate: credential, Data: json.RawMessage(`{"device_code":"a"}`)}
	raw, _, err := SealCompactRequest(p, d, req)
	if err != nil {
		t.Fatal(err)
	}
	o, err := OpenRequest(keys, p, raw)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.VerifyCertificate(keys.Profile(19, p.AppKey)); err == nil {
		t.Fatal("request check crossed product")
	}
	cert.Serial = "changed"
	fresh, err := SignCertificate(keys, cert)
	if err != nil {
		t.Fatal(err)
	}
	altered := *o
	altered.Request.Certificate = fresh
	if _, err := altered.VerifyCertificate(p); err == nil {
		t.Fatal("request check crossed credentials")
	}
	altered = *o
	altered.DevicePublic = PublicKey(&other.PublicKey)
	if _, err := altered.VerifyCertificate(p); err == nil {
		t.Fatal("request check crossed signing keys")
	}
	invalid := func(b []byte) {
		t.Helper()
		if _, err := OpenRequest(keys, p, b); err != ErrInvalid {
			t.Fatal("invalid v2 packet was accepted")
		}
	}
	wrong, _, err := SealCompactRequest(p, other, req)
	if err != nil {
		t.Fatal(err)
	}
	invalid(wrong)
	var e Envelope
	if !decode(raw, &e) {
		t.Fatal("invalid envelope")
	}
	signed, err := decrypt(keys.Encryption, e)
	if err != nil {
		t.Fatal(err)
	}
	rewrap := func(s string) {
		t.Helper()
		b, err := encrypt(&keys.Encryption.PublicKey, e.RequestID, p.AppKey, s)
		if err != nil {
			t.Fatal(err)
		}
		invalid(b)
	}
	header, body, _ := strings.Cut(signed, "\n")
	rewrap(header)
	rewrap(header + "\n")
	rewrap(header + "\n " + body) // even insignificant whitespace is signed
	rewrap(strings.Replace(signed, "session_private", "session_changed", 1))
	var v proof
	if !decode([]byte(body), &v) {
		t.Fatal("bad proof")
	}
	for _, change := range []func(*proof){
		func(x *proof) { x.DevicePublic = cert.DevicePublic },
		func(x *proof) { x.Certificate = "" },
		func(x *proof) { x.Certificate = "invalid" },
		func(x *proof) { x.RequestID = strings.Repeat("e", 32) },
		func(x *proof) { x.ProductID++ },
		func(x *proof) { x.IssuedAt = time.Now().Unix() - 3600 },
	} {
		modified := v
		change(&modified)
		s, err := sign(d, compactRequestType, modified)
		if err != nil {
			t.Fatal(err)
		}
		rewrap(s)
	}
	s, err := sign(d, compactResponseType, v)
	if err != nil {
		t.Fatal(err)
	}
	rewrap(s)
}
