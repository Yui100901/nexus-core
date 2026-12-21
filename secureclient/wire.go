package secureclient

import (
	"crypto"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"nexus-core/secureaccess"
)

type identity struct {
	DeviceCode     string `json:"device_code"`
	ProductID      uint   `json:"product_id"`
	VersionCode    string `json:"version_code"`
	LicenseKey     string `json:"license_key,omitempty"`
	RequestSession bool   `json:"request_session,omitempty"`
}

type state struct {
	Interval       int       `json:"heartbeat_interval,omitempty"`
	SessionExpires time.Time `json:"session_expires_at,omitempty"`
	Device         string    `json:"device_code"`
	Certificate    string    `json:"device_certificate"`
	Token          string    `json:"session_token"`
	Version        uint64    `json:"entitlement_version"`
}

type reply struct {
	Retryable  bool   `json:"retryable,omitempty"`
	RetryAfter int    `json:"retry_after,omitempty"`
	ID         string `json:"request_id"`
	Op         string `json:"op"`
	Code       int    `json:"code"`
	Reason     string `json:"reason"`
	Data       struct {
		Grace          *secureaccess.Grace `json:"offline_grace,omitempty"`
		Interval       int                 `json:"heartbeat_interval"`
		NodeID         uint                `json:"node_id"`
		ProductID      uint                `json:"product_id"`
		LicenseID      uint                `json:"license_id"`
		Certificate    string              `json:"device_certificate"`
		Token          string              `json:"session_token"`
		SessionExpires time.Time           `json:"session_expires_at"`
		Expiry         *time.Time          `json:"expired_at"`
		Version        uint64              `json:"entitlement_version"`
		Features       *string             `json:"feature_mask"`
		Online         bool                `json:"online"`
	} `json:"data"`
}

type client struct {
	licenseKey string
	grant      string
	compact    bool
	profile    secureaccess.Profile
	signer     crypto.Signer
	id         identity
	proof      string
	exchange   roundTrip
}

func load(dir string, enroll bool) (state, error) {
	path := filepath.Join(dir, "session.json")
	var s state
	err := privatePath(path, false)
	if enroll && errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &s) != nil || s.Certificate == "" || !strings.HasPrefix(s.Token, "session_") {
		return s, errors.New("missing or invalid session state")
	}
	return s, nil
}

func (s state) save(dir string) error {
	f, err := os.CreateTemp(dir, ".session-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(s)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, "session.json"))
}

func (c client) certificate(raw string) (secureaccess.Certificate, error) {
	cert, err := secureaccess.VerifyCertificate(c.profile, raw)
	pub, ok := c.signer.Public().(*ecdsa.PublicKey)
	if err != nil || !ok || cert.DevicePublic != secureaccess.PublicKey(pub) || cert.ProductID != c.profile.ProductID ||
		cert.AppKey != c.profile.AppKey || cert.NodeID == 0 || cert.LicenseID == 0 {
		return secureaccess.Certificate{}, errors.New("certificate does not match this application or device key")
	}
	return cert, nil
}

func (c client) send(op string, s state) (reply, error) {
	var r reply
	data := c.id
	req := secureaccess.Request{Op: op, Certificate: s.Certificate, Token: s.Token, Attestation: c.proof}
	switch op {
	case "activate", "register":
		data.LicenseKey, data.RequestSession = c.licenseKey, true
		req.Grant = c.grant
	}
	req.Data, _ = json.Marshal(data)
	seal := secureaccess.SealRequest
	if c.compact {
		seal = secureaccess.SealCompactRequest
	}
	body, pending, err := seal(c.profile, c.signer, req)
	if err != nil {
		return r, errors.New("could not seal request")
	}
	var sent secureaccess.Envelope
	if err := json.Unmarshal(body, &sent); err != nil {
		return r, err
	}
	response, err := c.exchange(body, sent.RequestID)
	if err != nil {
		return r, err
	}
	// A full queue can reject before the service opens our request. An
	// unsigned reply can only pause the client, never grant offline access.
	var outer reply
	if json.Unmarshal(response, &outer) == nil && outer.ID == sent.RequestID &&
		outer.Op == "secure" && outer.Code == 503 && outer.Reason == "service_overloaded" {
		return r, refusal(outer)
	}
	plain, err := pending.OpenResponse(response)
	if err != nil || json.Unmarshal(plain, &r) != nil || r.ID != sent.RequestID || r.Op != op {
		return r, errors.New("response authentication or correlation failed")
	}
	if r.Code != 200 {
		return r, refusal(r)
	}
	d, now := r.Data, time.Now()
	if d.ProductID != c.id.ProductID || d.LicenseID == 0 || d.NodeID == 0 ||
		!d.SessionExpires.After(now) || (d.Expiry != nil && !d.Expiry.After(now)) {
		return r, errors.New("missing identity or expired session")
	}
	return r, nil
}

// A session is durable before the first heartbeat. If a rotating request
// loses its response, report the failure rather than registering again.
func (c client) prepare(dir, op string, s *state) (secureaccess.Certificate, error) {
	var cert secureaccess.Certificate
	var err error
	if s.Certificate != "" {
		if s.Device != c.id.DeviceCode {
			return cert, errors.New("state belongs to another device")
		}
		cert, err = c.certificate(s.Certificate)
		if err != nil {
			return cert, err
		}
	}
	if op == "heartbeat" {
		return cert, nil
	}
	r, err := c.send(op, *s)
	if err != nil {
		return cert, err
	}
	d := r.Data
	if !strings.HasPrefix(d.Token, "session_") || (op != "resume" && d.Certificate == "") {
		return cert, errors.New("missing device certificate or session")
	}
	if cert.NodeID != 0 && (cert.NodeID != d.NodeID || cert.LicenseID != d.LicenseID) {
		return cert, errors.New("cannot switch bindings in an existing state directory")
	}
	if d.Certificate != "" {
		cert, err = c.certificate(d.Certificate)
		if err != nil {
			return cert, err
		}
		s.Certificate = d.Certificate
	}
	if cert.NodeID != d.NodeID || cert.LicenseID != d.LicenseID {
		return cert, errors.New("certificate identity mismatch")
	}
	s.Device, s.Token, s.SessionExpires = c.id.DeviceCode, d.Token, d.SessionExpires
	s.Version = max(s.Version, d.Version)
	if op != "resume" {
		s.Interval = d.Interval
	}
	return cert, s.save(dir)
}

func confirm(dir string, s *state, cert secureaccess.Certificate, r reply) error {
	d := r.Data
	if !d.Online || d.NodeID != cert.NodeID || d.LicenseID != cert.LicenseID ||
		d.Version == 0 || d.Version < s.Version || d.Features == nil {
		return errors.New("no current online confirmation for this binding")
	}
	// Heartbeats extend the idle deadline without changing the token.
	// Checkpoint it occasionally, not on every tick.
	if d.Version > s.Version || s.SessionExpires.Before(time.Now().Add(2*time.Minute)) {
		s.Version, s.SessionExpires = d.Version, d.SessionExpires
		return s.save(dir)
	}
	return nil
}
