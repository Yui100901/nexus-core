package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"

	"nexus-core/secureaccess"
)

var profile secureaccess.Profile

type secureDevice struct {
	signer      *ecdsa.PrivateKey
	certificate string
}

func setupSecure(id uint) {
	var settings struct {
		Profile secureaccess.Profile `json:"profile"`
	}
	data := admin(fmt.Sprintf("/products/%d/access-security", id), Map{"action": "enable", "confirm": true})
	check(json.Unmarshal(data, &settings))
	profile = settings.Profile
	if profile.ProductID != id || profile.AppKey == "" || profile.EncryptionKey == "" || profile.SigningKey == "" {
		log.Fatal("secure profile omitted")
	}
}
func (d *device) newSecureDevice() {
	signer, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(err)
	d.secure = &secureDevice{signer: signer}
}
func (d *device) secureCall(op string) (reply, error) {
	payload := Map{"device_code": d.name, "product_id": 1, "version_code": "1.0.0"}
	req := secureaccess.Request{Op: op}
	if op == "heartbeat" {
		req.Token = d.session
		req.Certificate = d.secure.certificate
	} else {
		payload["license_key"] = d.grant.Key
		payload["request_session"] = true
	}
	req.Data = encode(payload)
	seal := secureaccess.SealRequest
	if cfg.Compact {
		seal = secureaccess.SealCompactRequest
	}
	raw, pending, err := seal(profile, d.secure.signer, req)
	if err != nil {
		return reply{}, errors.New("request seal failed")
	}
	wire, err := d.exchange("/access/secure", raw, "")
	if err != nil {
		return reply{}, err
	}
	plain, err := pending.OpenResponse(wire)
	if err != nil {
		return reply{}, errors.New("response verification failed")
	}
	body, err := decode(plain, "", "")
	if err != nil {
		return reply{}, err
	}
	var r reply
	if json.Unmarshal(body, &r) != nil {
		return reply{}, errors.New("invalid response body")
	}
	if op != "heartbeat" {
		var enrollment struct {
			Certificate string `json:"device_certificate"`
		}
		if json.Unmarshal(body, &enrollment) != nil || enrollment.Certificate == "" {
			return reply{}, errors.New("device certificate missing")
		}
		certificate, err := secureaccess.VerifyCertificate(profile, enrollment.Certificate)
		if err != nil || certificate.DevicePublic != secureaccess.PublicKey(&d.secure.signer.PublicKey) ||
			certificate.LicenseID != d.grant.ID || certificate.NodeID != r.NodeID {
			return reply{}, errors.New("device certificate mismatch")
		}
		d.secure.certificate = enrollment.Certificate
	}
	return r, nil
}
