package api

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"nexus-core/domain/service"
	"nexus-core/global"
	"nexus-core/persistence/base"
	"nexus-core/persistence/model"
	"nexus-core/secureaccess"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func secureScenario(t *testing.T) (*simpleProductScenario, *AccessController) {
	t.Helper()
	t.Setenv("NEXUS_ACCESS_KEY_DIR", t.TempDir())
	t.Setenv("NEXUS_LICENSE_HMAC_FILE", filepath.Join(t.TempDir(), "hmac.key"))
	s := newSimpleProductScenario(t, 3, 2)
	if err := base.EnableLicenseHMAC(global.DB); err != nil {
		t.Fatal(err)
	}
	old := WebEngine
	t.Cleanup(func() { WebEngine = old })
	WebEngine = NewServer()
	controller := RegisterDefaultRoutes()
	s.router = WebEngine
	return s, controller
}

func secureProfile(t *testing.T, s *simpleProductScenario, action string) secureaccess.Profile {
	t.Helper()
	data := doJSON(t, s.router, "POST", "/products/"+uintString(s.productID)+"/access-security", gin.H{"action": action, "confirm": true}).Data.(map[string]any)
	b, _ := json.Marshal(data["profile"])
	var p secureaccess.Profile
	if json.Unmarshal(b, &p) != nil || p.ProductID != s.productID || p.AppKey == "" {
		t.Fatal("missing application profile")
	}
	return p
}

func secureSigner(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func secureInput(s *simpleProductScenario, op string) secureaccess.Request {
	v := sessionBody(s, "secure-device")
	if op == "activate" || op == "register" {
		v["license_key"], v["request_session"] = s.licenseKey, true
	}
	data, _ := json.Marshal(v)
	return secureaccess.Request{Op: op, Data: data}
}

func secureCall(t *testing.T, p secureaccess.Profile, k *ecdsa.PrivateKey, req secureaccess.Request, send func([]byte) []byte, want int) gin.H {
	t.Helper()
	return secureWireCall(t, p, k, req, send, want, false)
}

func secureWireCall(t *testing.T, p secureaccess.Profile, k *ecdsa.PrivateKey, req secureaccess.Request, send func([]byte) []byte, want int, compact bool) gin.H {
	t.Helper()
	seal := secureaccess.SealRequest
	if compact {
		seal = secureaccess.SealCompactRequest
	}
	raw, pending, err := seal(p, k, req)
	if err != nil {
		t.Fatal(err)
	}
	reply := send(raw)
	body, err := pending.OpenResponse(reply)
	if err != nil {
		t.Fatalf("invalid sealed response for %s: %v", req.Op, err)
	}
	var got accessTestReply
	if json.Unmarshal(body, &got) != nil || got.Code != want || want != 200 && got.Data != nil {
		t.Fatalf("%s code=%d reason=%q expected=%d", req.Op, got.Code, got.Reason, want)
	}
	if want == 200 && req.Op == "heartbeat" && got.Data["online"] != true {
		t.Fatal("no online confirmation")
	}
	for _, frame := range [][]byte{raw, reply} {
		for _, v := range []any{"secure-device", "license_key", "device_certificate", "session_token", req.Certificate, req.Token, req.Grant, got.Data["session_token"], got.Data["device_certificate"], got.Data["node_token"]} {
			if secret, ok := v.(string); ok && secret != "" && bytes.Contains(frame, []byte(secret)) {
				t.Fatal("credential visible in envelope")
			}
		}
	}
	return got.Data
}

func secureBeat(t *testing.T, s *simpleProductScenario, p secureaccess.Profile, k *ecdsa.PrivateKey, d gin.H) secureaccess.Request {
	t.Helper()
	req := secureInput(s, "heartbeat")
	req.Token, _ = d["session_token"].(string)
	req.Certificate, _ = d["device_certificate"].(string)
	c, err := secureaccess.VerifyCertificate(p, req.Certificate)
	if err != nil || req.Token == "" || c.LicenseID != s.licenseID || c.DevicePublic != secureaccess.PublicKey(&k.PublicKey) || float64(c.NodeID) != d["node_id"] {
		t.Fatal("invalid device certificate or missing session")
	}
	return req
}

func secureSocket(t *testing.T, s *simpleProductScenario) func([]byte) []byte {
	t.Helper()
	ws := dialAccessWS(t, accessWSURL(t, s.router))
	return func(raw []byte) []byte {
		t.Helper()
		if err := ws.WriteMessage(websocket.TextMessage, raw); err != nil {
			t.Fatal(err)
		}
		kind, b, err := ws.ReadMessage()
		if err != nil || kind != websocket.TextMessage {
			t.Fatal("invalid websocket response")
		}
		return b
	}
}

func TestSecureAccessLifecycle(t *testing.T) {
	s, _ := secureScenario(t)
	before := activateSession(t, s, "legacy", "")
	expectStatus(t, s.router, before, "POST", sessionBeatPath, sessionBody(s, "legacy"), 200)
	p := secureProfile(t, s, "enable")
	expectStatus(t, s.router, before, "POST", sessionBeatPath, sessionBody(s, "legacy"), 403)
	legacy := sessionBody(s, "secure-device")
	legacy["license_key"] = s.licenseKey
	for _, path := range []string{"/access/register", sessionBeatPath} {
		expectStatus(t, s.router, "", "POST", path, legacy, 403)
	}
	k, other := secureSigner(t), secureSigner(t)
	server := httptest.NewTLSServer(s.router)
	defer server.Close()
	post := func(b []byte) []byte {
		t.Helper()
		res, err := server.Client().Post(server.URL+"/access/secure", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("secure HTTP status %d: %v", res.StatusCode, err)
		}
		return raw
	}
	sendWS := secureSocket(t, s)
	activate := secureInput(s, "activate")
	first := secureCall(t, p, k, activate, post, 200)
	beat := secureBeat(t, s, p, k, first)
	expectStatus(t, s.router, beat.Token, "POST", sessionBeatPath, sessionBody(s, "secure-device"), 403)
	bare := beat
	bare.Certificate = ""
	secureCall(t, p, k, bare, post, 403)
	secureCall(t, p, other, beat, sendWS, 403)
	secureCall(t, p, k, beat, sendWS, 200)
	// Replay the identical signed bytes on a different transport. Only
	// consume the second reply, since Pending accepts exactly one response.
	secureCall(t, p, k, beat, func(raw []byte) []byte { post(raw); return sendWS(raw) }, 409)
	resume := secureInput(s, "resume")
	resume.Certificate = beat.Certificate
	secureCall(t, p, k, resume, post, 409)
	resume.Token = beat.Token
	rotated := secureCall(t, p, k, resume, sendWS, 200)
	secureCall(t, p, k, beat, post, 403)
	beat.Token = rotated["session_token"].(string)
	if err := global.DB.Exec("UPDATE node_license_binding SET session_expires_ns=1 WHERE node_id=?", first["node_id"]).Error; err != nil {
		t.Fatal(err)
	}
	resume.Token = ""
	next := secureCall(t, p, k, resume, post, 200)
	if next["session_expires_at"] == nil || next["session_token"] == beat.Token {
		t.Fatal("resume failed to rotate session")
	}
	beat.Token = next["session_token"].(string)
	secureCall(t, p, k, beat, sendWS, 200)
	path := "/licenses/" + uintString(s.licenseID)
	doJSON(t, s.router, "POST", path+"/force-offline", nil)
	secureCall(t, p, k, beat, post, 403)
	secureCall(t, p, k, resume, post, 403)
	secureCall(t, p, k, activate, post, 403)
	secureCall(t, p, other, activate, post, 403)
	issueGrant := func() string {
		t.Helper()
		g := doJSON(t, s.router, "POST", path+"/device-grants", gin.H{"device_code": "secure-device", "confirm": true}).Data.(map[string]any)
		grant, _ := g["grant"].(string)
		until, _ := g["expires_at"].(string)
		expires, err := time.Parse(time.RFC3339Nano, until)
		if err != nil || grant == "" || time.Until(expires) < 9*time.Minute || time.Until(expires) > 10*time.Minute {
			t.Fatal("invalid recovery grant or expiry")
		}
		return grant
	}
	activate.Grant = issueGrant()
	if err := global.DB.Exec("UPDATE node_license_binding SET recovery_until=1 WHERE node_id=?", first["node_id"]).Error; err != nil {
		t.Fatal(err)
	}
	secureCall(t, p, other, activate, post, 403)
	activate.Grant = issueGrant()
	recovered := secureCall(t, p, other, activate, sendWS, 200)
	replacement := secureBeat(t, s, p, other, recovered)
	secureCall(t, p, other, replacement, post, 200)
	secureCall(t, p, k, resume, post, 403)
	secureCall(t, p, k, activate, post, 403)
	newP := secureProfile(t, s, "rotate")
	if p.AppKey == newP.AppKey || p.SigningKey == newP.SigningKey || p.EncryptionKey == newP.EncryptionKey {
		t.Fatal("application keys not rotated")
	}
	raw, _, err := secureaccess.SealRequest(p, other, replacement)
	if err != nil {
		t.Fatal(err)
	}
	expectStatus(t, s.router, "", "POST", "/access/secure", json.RawMessage(raw), 403)
	secureCall(t, newP, other, replacement, post, 403)
	activate.Grant = ""
	fresh := secureCall(t, newP, other, activate, post, 200)
	secureCall(t, newP, other, secureBeat(t, s, newP, other, fresh), sendWS, 200)
}

func TestSecureRenewAfterExpiry(t *testing.T) {
	s, _ := secureScenario(t)
	p, k := secureProfile(t, s, "enable"), secureSigner(t)
	ws := secureSocket(t, s)
	activate := secureInput(s, "activate")
	first := secureCall(t, p, k, activate, ws, 200)
	beat := secureBeat(t, s, p, k, first)
	secureCall(t, p, k, beat, ws, 200)
	// A renewal can arrive before the client observes natural expiry.
	if err := global.DB.Model(&model.License{}).Where("id = ?", s.licenseID).Update("expired_at", time.Now().Add(-time.Minute)).Error; err != nil {
		t.Fatal(err)
	}
	doJSON(t, s.router, "POST", "/licenses/"+uintString(s.licenseID)+"/renew", gin.H{"extra_hours": 24})
	secureCall(t, p, k, beat, ws, 403)
	resume := secureInput(s, "resume")
	resume.Certificate = beat.Certificate
	secureCall(t, p, k, resume, ws, 403)
	secureCall(t, p, secureSigner(t), activate, ws, 403)
	fresh := secureCall(t, p, k, activate, ws, 200)
	secureCall(t, p, k, secureBeat(t, s, p, k, fresh), ws, 200)
}

func TestSecureApplicationIsolation(t *testing.T) {
	s, _ := secureScenario(t)
	p, k := secureProfile(t, s, "enable"), secureSigner(t)
	product := doJSON(t, s.router, "POST", "/products", gin.H{"name": "other-app"}).Data.(map[string]any)
	other := &simpleProductScenario{router: s.router, productID: uint(product["id"].(float64))}
	q := secureProfile(t, other, "enable")
	if p.AppKey == q.AppKey || p.SigningKey == q.SigningKey || p.EncryptionKey == q.EncryptionKey {
		t.Fatal("products share an application key")
	}
	ws := secureSocket(t, s)
	enroll := secureInput(s, "register")
	secureCall(t, q, k, enroll, ws, 403)
	first := secureCall(t, p, k, enroll, ws, 200)
	beat := secureBeat(t, s, p, k, first)
	foreign := beat
	foreign.Data = secureInput(other, "heartbeat").Data
	secureCall(t, q, k, foreign, ws, 403)
	secureProfile(t, other, "rotate")
	secureCall(t, p, k, beat, ws, 200)
}

func TestSecureConcurrentReplay(t *testing.T) {
	s, ctrl := secureScenario(t)
	p, k := secureProfile(t, s, "enable"), secureSigner(t)
	first := secureCall(t, p, k, secureInput(s, "register"), secureSocket(t, s), 200)
	raw, _, err := secureaccess.SealRequest(p, k, secureBeat(t, s, p, k, first))
	if err != nil {
		t.Fatal(err)
	}
	// Inspect results before sealing. The device SDK will only open a single
	// response to a request, even when several handlers receive its bytes.
	start := make(chan struct{})
	results := make(chan error, 8)
	for range cap(results) {
		go func() {
			<-start
			ctx, opened, err := service.OpenSecure(t.Context(), p.AppKey, raw)
			if err == nil {
				_, err = ctrl.runSecure(ctx, opened.Request)
			}
			results <- err
		}()
	}
	close(start)
	accepted := 0
	for range cap(results) {
		if err := <-results; err == nil {
			accepted++
		} else if service.ErrorKindOf(err) != service.ErrorKindConflict {
			t.Errorf("unexpected replay result: %v", err)
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted %d copies of one heartbeat", accepted)
	}
}

// Called from the real broker CI job, alongside the legacy and control paths.
func testSecureBroker(t *testing.T) {
	broker := prepareMosquitto(t)
	topic := broker.prefix + "/alpha"
	acl := fmt.Sprintf("user publisher\ntopic read %[1]s/request\ntopic write %[1]s/response\nuser alpha\ntopic write %[1]s/request\ntopic read %[1]s/response\n", topic)
	if err := os.WriteFile(filepath.Join(broker.dir, "acl"), []byte(acl), 0600); err != nil {
		t.Fatal(err)
	}
	broker.start(t)
	s, ctrl := secureScenario(t)
	t.Setenv("NEXUS_MQTT_ACCESS_PASSWORD", broker.passwords["publisher"])
	addr := "tcp://" + broker.addr
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done, err := ctrl.StartMQTTAccess(ctx, global.MQTTAccessConfig{Enabled: true, BrokerURL: addr, Username: "publisher", TopicPrefix: broker.prefix})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("MQTT shutdown timed out")
		}
	})
	client, inbox := subscribeMQTTNode(t, addr, "alpha", broker.passwords["alpha"], topic+"/response")
	send := func(raw []byte) []byte {
		t.Helper()
		if bytes.Contains(raw, []byte(s.licenseKey)) {
			t.Fatal("MQTT exposed License Key")
		}
		// The server subscribes asynchronously. Resend exactly the same
		// encrypted frame during startup so duplicate suppression applies.
		for range 20 {
			tok := client.Publish(topic+"/request", 1, false, raw)
			if !tok.WaitTimeout(2*time.Second) || tok.Error() != nil {
				t.Fatal("MQTT publish failed")
			}
			select {
			case m := <-inbox:
				if m.Retained() || m.Qos() != 1 || m.Topic() != topic+"/response" || bytes.Contains(m.Payload(), []byte(s.licenseKey)) {
					t.Fatal("invalid MQTT response")
				}
				return m.Payload()
			case <-time.After(250 * time.Millisecond):
			}
		}
		t.Fatal("secure MQTT timeout")
		return nil
	}
	p, k := secureProfile(t, s, "enable"), secureSigner(t)
	d := secureCall(t, p, k, secureInput(s, "register"), send, 200)
	beat := secureBeat(t, s, p, k, d)
	secureCall(t, p, k, beat, secureSocket(t, s), 200)
	secureCall(t, p, k, beat, send, 200)
	secureWireCall(t, p, k, beat, send, 200, true)
	doJSON(t, s.router, "POST", "/licenses/"+uintString(s.licenseID)+"/force-offline", nil)
	secureCall(t, p, k, beat, send, 403)
}

// Reuse one enrollment and session across versions. Replaying the exact
// compact ciphertext on a different connection must fail before renewal.
func TestSecureCompactInteroperability(t *testing.T) {
	s, _ := secureScenario(t)
	p, k := secureProfile(t, s, "enable"), secureSigner(t)
	ws := secureSocket(t, s)
	register := secureInput(s, "activate")
	activation := secureWireCall(t, p, k, register, ws, 200, true)
	beat := secureBeat(t, s, p, k, activation)
	secureCall(t, p, k, beat, ws, 200)
	server := httptest.NewTLSServer(s.router)
	defer server.Close()
	post := func(raw []byte) []byte {
		res, err := server.Client().Post(server.URL+"/access/secure", "application/json", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("secure status %d: %v", res.StatusCode, err)
		}
		return data
	}
	secureWireCall(t, p, k, beat, post, 200, true)
	secureWireCall(t, p, k, beat, func(raw []byte) []byte { post(raw); return ws(raw) }, 409, true)
	resume := secureInput(s, "resume")
	resume.Certificate, resume.Token = beat.Certificate, beat.Token
	renewed := secureWireCall(t, p, k, resume, ws, 200, true)
	secureCall(t, p, k, beat, ws, 403)
	beat.Token = renewed["session_token"].(string)
	secureCall(t, p, k, beat, post, 200)
	doJSON(t, s.router, "POST", "/licenses/"+uintString(s.licenseID)+"/force-offline", nil)
	secureWireCall(t, p, k, beat, post, 403, true)
}
