package secureaccess

import (
	"crypto"
	"encoding/json"
	"strings"
	"testing"
)

type sealFunc func(Profile, crypto.Signer, Request) ([]byte, *Pending, error)

// Includes both peers and all three signature checks, including validation of
// the app-issued certificate on each request. No connection setup or SQLite.
func benchmarkSecureHeartbeat(b *testing.B, seal sealFunc) {
	keys, err := NewKeys()
	if err != nil {
		b.Fatal(err)
	}
	p := keys.Profile(17, "0123456789abcdef0123456789abcdef")
	device, err := newPrivate()
	if err != nil {
		b.Fatal(err)
	}
	c := Certificate{ProductID: p.ProductID, AppKey: p.AppKey, NodeID: 1000, LicenseID: 1000, Serial: strings.Repeat("f", 32), DevicePublic: PublicKey(&device.PublicKey)}
	credential, err := SignCertificate(keys, c)
	if err != nil {
		b.Fatal(err)
	}
	req := Request{Op: "heartbeat", Token: "session_" + strings.Repeat("x", 43), Certificate: credential, Data: json.RawMessage(`{"product_id":17,"version_code":"1.0.0","device_code":"device-a"}`)}
	b.ReportAllocs()
	var size int
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		raw, pending, err := seal(p, device, req)
		if err != nil {
			b.Fatal(err)
		}
		o, err := OpenRequest(keys, p, raw)
		if err != nil {
			b.Fatal(err)
		}
		got, err := o.VerifyCertificate(p)
		if err != nil || got != c || got.DevicePublic != o.DevicePublic {
			b.Fatal("certificate mismatch")
		}
		data := []byte(`{"request_id":"` + o.Request.RequestID + `","op":"heartbeat","code":200,"message":"ok","data":{"online":true,"product_id":17,"license_id":1000,"node_id":1000,"feature_mask":"tier.pro","entitlement_version":1,"expired_at":"2026-12-31T10:00:00Z"}}`)
		reply, err := o.SealResponse(data)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := pending.OpenResponse(reply); err != nil {
			b.Fatal(err)
		}
		size = len(raw) + len(reply)
	}
	b.ReportMetric(float64(size), "wire-B/op")
}

func BenchmarkSecureHeartbeatV1(b *testing.B) { benchmarkSecureHeartbeat(b, SealRequest) }
func BenchmarkSecureHeartbeatV2(b *testing.B) { benchmarkSecureHeartbeat(b, SealCompactRequest) }
