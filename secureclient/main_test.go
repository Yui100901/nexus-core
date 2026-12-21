package secureclient

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"nexus-core/secureaccess"
)

func TestDeviceLifecycle(t *testing.T) {
	t.Run("v1", func(t *testing.T) { testDeviceLifecycle(t, false) })
	t.Run("v2", func(t *testing.T) { testDeviceLifecycle(t, true) })
}

func testDeviceLifecycle(t *testing.T, compact bool) {
	t.Setenv("NEXUS_LICENSE_KEY", "test-license-key")
	t.Setenv("NEXUS_DEVICE_GRANT", "one-use-grant")
	t.Setenv("NEXUS_TPM_HANDLE", "")
	if err := os.Unsetenv("NEXUS_TPM_HANDLE"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keys, err := secureaccess.NewKeys()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := deviceSigner(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	c := client{
		compact: compact, licenseKey: "test-license-key", grant: "one-use-grant",
		profile: keys.Profile(3, strings.Repeat("a", 32)),
		signer:  signer,
		id:      identity{DeviceCode: "test", ProductID: 3, VersionCode: "1.0.0"},
	}
	token := "session_first"
	var cert string
	var operations []string
	var deny, wrongDevice bool
	c.exchange = func(raw []byte, id string) ([]byte, error) {
		t.Helper()
		for _, v := range []string{"test-license-key", "one-use-grant", token} {
			if bytes.Contains(raw, []byte(v)) {
				t.Fatal("sensitive data outside sealed message")
			}
		}
		opened, err := secureaccess.OpenRequest(keys, c.profile, raw)
		if err != nil {
			t.Fatal(err)
		}
		req := opened.Request
		operations = append(operations, req.Op)
		var subject identity
		if id != req.RequestID || json.Unmarshal(req.Data, &subject) != nil || subject.DeviceCode != c.id.DeviceCode || subject.ProductID != 3 {
			t.Fatal("invalid request identity")
		}
		r := reply{ID: id, Op: req.Op, Code: 200}
		r.Data.ProductID, r.Data.LicenseID, r.Data.NodeID = 3, 4, 5
		r.Data.SessionExpires = time.Now().Add(time.Minute)
		if req.Op == "activate" {
			if subject.LicenseKey != "test-license-key" || !subject.RequestSession || req.Grant != "one-use-grant" {
				t.Fatal("missing enrollment fields")
			}
			cert, err = secureaccess.SignCertificate(keys, secureaccess.Certificate{AppKey: c.profile.AppKey, ProductID: 3, LicenseID: 4, NodeID: 5, DevicePublic: opened.DevicePublic, Serial: "first"})
			if err != nil {
				t.Fatal(err)
			}
			r.Data.Certificate, r.Data.Token = cert, token
		} else {
			if req.Grant != "" || subject.LicenseKey != "" || subject.RequestSession || req.Token != token || req.Certificate != cert {
				t.Fatal("invalid proof or enrollment data leaked into subsequent requests")
			}
			switch req.Op {
			case "resume":
				token = "session_rotated"
				r.Data.Token = token
			case "heartbeat":
				features := ""
				r.Data.Online, r.Data.Version, r.Data.Features = true, 1, &features
				if wrongDevice {
					r.Data.NodeID++
				}
			default:
				t.Fatal("unexpected operation")
			}
		}
		if deny {
			r.Code, r.Reason = 403, "session_invalid"
		}
		payload, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return opened.SealResponse(payload)
	}
	if err := c.verify(dir, "activate", state{}); err != nil {
		t.Fatal(err)
	}
	// Simulate process restart and ensure nothing depends on the original key.
	t.Setenv("NEXUS_LICENSE_KEY", "")
	c.signer, err = deviceSigner(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"heartbeat", "resume", "heartbeat"} {
		s, err := load(dir, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.verify(dir, op, s); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(operations, ",") != "activate,heartbeat,heartbeat,resume,heartbeat,heartbeat" {
		t.Fatal("unexpected operation sequence")
	}
	s, err := load(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if s.Token != token || s.Version != 1 {
		t.Fatal("stale state")
	}
	wrongDevice = true
	if c.verify(dir, "heartbeat", s) == nil {
		t.Fatal("identity mismatch accepted")
	}
	wrongDevice, deny = false, true
	before := len(operations)
	if c.verify(dir, "heartbeat", s) == nil || len(operations) != before+1 {
		t.Fatal("denial retried or ignored")
	}
	c.exchange = func([]byte, string) ([]byte, error) { return []byte(`{"code":200,"data":{"online":true}}`), nil }
	if c.verify(dir, "heartbeat", s) == nil {
		t.Fatal("unprotected reply accepted")
	}
	c.signer, err = deviceSigner(t.TempDir(), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.certificate(s.Certificate); err == nil {
		t.Fatal("certificate accepted with another key")
	}
}

func TestLocalProtection(t *testing.T) {
	t.Setenv("NEXUS_TPM_HANDLE", "")
	if err := os.Unsetenv("NEXUS_TPM_HANDLE"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := deviceSigner(dir, false); err == nil {
		t.Fatal("unexpected key creation on heartbeat")
	}
	if _, err := deviceSigner(dir, true); err != nil {
		t.Fatal(err)
	}
	if err := (state{Device: "test", Token: "session_test", Certificate: "certificate"}).save(dir); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"device.p8", "session.json"} {
		path := filepath.Join(dir, f)
		if err := privatePath(path, false); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "windows" {
			continue
		}
		if os.Chmod(path, 0644) != nil || privatePath(path, false) == nil {
			t.Fatal("public state permitted")
		}
	}
}

func TestEndpoints(t *testing.T) {
	for _, url := range []string{"http://host/access/secure", "ws://host/access/ws", "tcp://host:1883", "https://example.invalid/access/secure?token=unexpected", "wss://user@example.invalid/access/ws"} {
		if _, _, err := connect(t.Context(), url, "", ""); err == nil {
			t.Fatal("invalid endpoint accepted")
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/access/secure" {
			t.Error("redirect followed")
		}
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	send, closeTransport, err := connect(t.Context(), server.URL+"/access/secure", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer closeTransport()
	if _, err := send([]byte("{}"), ""); err == nil {
		t.Fatal("redirect accepted")
	}
}

func TestTPMNoFallback(t *testing.T) {
	dir := t.TempDir()
	for _, handle := range []string{"", "invalid"} {
		t.Setenv("NEXUS_TPM_HANDLE", handle)
		if _, err := deviceSigner(dir, true); err == nil {
			t.Fatal("invalid TPM handle was accepted")
		}
		if _, err := os.Stat(filepath.Join(dir, "device.p8")); !os.IsNotExist(err) {
			t.Fatal("unexpected software key")
		}
	}
}

// Legacy one-shot operation sequence exercised by TestDeviceLifecycle.
func (c client) verify(dir, op string, s state) error {
	cert, err := c.prepare(dir, op, &s)
	if err != nil {
		return err
	}
	r, err := c.send("heartbeat", s)
	if err != nil {
		return err
	}
	return confirm(dir, &s, cert, r)
}
