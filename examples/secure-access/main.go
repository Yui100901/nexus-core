// Command secure-access enrolls one device or reuses its certificate, then checks one heartbeat.
package main

import (
	"crypto"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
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
	Device      string `json:"device_code"`
	Certificate string `json:"device_certificate"`
	Token       string `json:"session_token"`
	Version     uint64 `json:"entitlement_version"`
}

type reply struct {
	ID     string `json:"request_id"`
	Op     string `json:"op"`
	Code   int    `json:"code"`
	Reason string `json:"reason"`
	Data   struct {
		NodeID         uint       `json:"node_id"`
		ProductID      uint       `json:"product_id"`
		LicenseID      uint       `json:"license_id"`
		Certificate    string     `json:"device_certificate"`
		Token          string     `json:"session_token"`
		SessionExpires time.Time  `json:"session_expires_at"`
		Expiry         *time.Time `json:"expired_at"`
		Version        uint64     `json:"entitlement_version"`
		Features       *string    `json:"feature_mask"`
		Online         bool       `json:"online"`
	} `json:"data"`
}

type client struct {
	compact  bool
	profile  secureaccess.Profile
	signer   crypto.Signer
	id       identity
	proof    string
	exchange roundTrip
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	profile := flag.String("profile", "", "trusted application profile JSON")
	dir := flag.String("state", "", "private directory for one binding")
	device := flag.String("device", "", "stable device code")
	version := flag.String("version", "1.0.0", "product version")
	op := flag.String("op", "heartbeat", "activate, register, resume or heartbeat")
	endpoint := flag.String("url", "http://127.0.0.1:8080/access/secure", "HTTPS, WSS or MQTT endpoint")
	channel := flag.String("channel", "", "MQTT channel")
	prefix := flag.String("prefix", "nexus/access/v1", "MQTT topic prefix")
	compact := flag.Bool("compact", false, "use v2 signed compact messages (requires a v2 server)")
	flag.Parse()
	enroll := *op == "activate" || *op == "register"
	if flag.NArg() != 0 || *dir == "" || *device == "" || *version == "" ||
		(!enroll && *op != "resume" && *op != "heartbeat") {
		return errors.New("provide -state, -device, -version and a valid -op")
	}
	c := client{compact: *compact}
	raw, err := os.ReadFile(*profile)
	if err != nil || json.Unmarshal(raw, &c.profile) != nil || c.profile.ProductID == 0 || c.profile.AppKey == "" {
		return errors.New("expected -profile to contain the trusted profile object")
	}
	c.id = identity{DeviceCode: *device, ProductID: c.profile.ProductID, VersionCode: *version}
	if enroll {
		if os.Getenv("NEXUS_LICENSE_KEY") == "" {
			return errors.New("enrollment requires NEXUS_LICENSE_KEY")
		}
		if err := os.Mkdir(*dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	if err := privatePath(*dir, true); err != nil {
		return err
	}
	c.proof, err = attestation()
	if err != nil {
		return err
	}
	s, err := load(*dir, enroll)
	if err != nil {
		return err
	}
	c.signer, err = deviceSigner(*dir, enroll && s.Certificate == "")
	if err != nil {
		return err
	}
	conn, closeConn, err := connect(*endpoint, *prefix, *channel)
	if err != nil {
		return err
	}
	defer closeConn()
	c.exchange = conn
	return c.verify(*dir, *op, s)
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
		data.LicenseKey, data.RequestSession = os.Getenv("NEXUS_LICENSE_KEY"), true
		req.Grant = os.Getenv("NEXUS_DEVICE_GRANT")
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
	plain, err := pending.OpenResponse(response)
	if err != nil || json.Unmarshal(plain, &r) != nil || r.ID != sent.RequestID || r.Op != op {
		return r, errors.New("response authentication or correlation failed")
	}
	if r.Code != 200 {
		return r, fmt.Errorf("%s refused (code=%d reason=%q)", op, r.Code, r.Reason)
	}
	d, now := r.Data, time.Now()
	if d.ProductID != c.id.ProductID || d.LicenseID == 0 || d.NodeID == 0 ||
		!d.SessionExpires.After(now) || (d.Expiry != nil && !d.Expiry.After(now)) {
		return r, errors.New("missing identity or expired session")
	}
	return r, nil
}

func (c client) verify(dir, op string, s state) error {
	var cert secureaccess.Certificate
	var err error
	if s.Certificate != "" {
		if s.Device != c.id.DeviceCode {
			return errors.New("state belongs to another device")
		}
		cert, err = c.certificate(s.Certificate)
		if err != nil {
			return err
		}
	}
	if op != "heartbeat" {
		r, err := c.send(op, s)
		if err != nil {
			return err
		}
		d := r.Data
		if !strings.HasPrefix(d.Token, "session_") || (op != "resume" && d.Certificate == "") {
			return errors.New("missing device certificate or session")
		}
		if cert.NodeID != 0 && (cert.NodeID != d.NodeID || cert.LicenseID != d.LicenseID) {
			return errors.New("cannot switch bindings in an existing state directory")
		}
		if d.Certificate != "" {
			cert, err = c.certificate(d.Certificate)
			if err != nil {
				return err
			}
			s.Certificate = d.Certificate
		}
		if cert.NodeID != d.NodeID || cert.LicenseID != d.LicenseID {
			return errors.New("certificate identity mismatch")
		}
		s.Device, s.Token = c.id.DeviceCode, d.Token
		s.Version = max(s.Version, d.Version)
		// A failed or delayed first heartbeat must not lose the new session.
		if err := s.save(dir); err != nil {
			return err
		}
	}
	r, err := c.send("heartbeat", s)
	if err != nil {
		return err
	}
	d := r.Data
	if !d.Online || d.NodeID != cert.NodeID || d.LicenseID != cert.LicenseID || d.Version == 0 ||
		d.Version < s.Version || d.Features == nil {
		return errors.New("no current online confirmation for this binding")
	}
	if d.Version > s.Version {
		s.Version = d.Version
		if err := s.save(dir); err != nil {
			return err
		}
	}
	fmt.Printf("heartbeat online=true product_id=%d node_id=%d license_id=%d entitlement_version=%d\n", d.ProductID, d.NodeID, d.LicenseID, d.Version)
	return nil
}
