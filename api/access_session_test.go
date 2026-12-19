package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"nexus-core/global"
	"nexus-core/monitor"
	"nexus-core/persistence/base"
	"nexus-core/persistence/model"
)

const sessionBeatPath = "/access/heartbeat"

func sessionBody(s *simpleProductScenario, device string) gin.H {
	return gin.H{"product_id": s.productID, "device_code": device, "version_code": "1.0.0"}
}

func activateSession(t *testing.T, s *simpleProductScenario, device, previous string) string {
	t.Helper()
	body := sessionBody(s, device)
	body["license_key"], body["request_session"] = s.licenseKey, true
	data := doJSONWithToken(t, s.router, previous, "POST", "/access/register", body).Data.(map[string]any)
	token, _ := data["session_token"].(string)
	s.nodes[device] = uint(data["node_id"].(float64))
	expires, err := time.Parse(time.RFC3339Nano, data["session_expires_at"].(string))
	if token == "" || err != nil || time.Until(expires) < 14*time.Minute || time.Until(expires) > 15*time.Minute {
		t.Fatal("missing access session or incorrect idle timeout")
	}
	return token
}

func sessionBinding(t *testing.T, s *simpleProductScenario, device string) model.NodeLicenseBinding {
	t.Helper()
	var row model.NodeLicenseBinding
	if err := global.DB.Where("node_id = ? AND license_id = ?", s.nodes[device], s.licenseID).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

func TestAccessSessionIsolationAndRotation(t *testing.T) {
	s := newSimpleProductScenario(t, 2, 2)
	router := defaultRoutes(t)
	s.router = router
	var log bytes.Buffer
	writer := gin.DefaultWriter
	gin.DefaultWriter = &log
	defer func() { gin.DefaultWriter = writer }()
	a, b := sessionBody(s, "a"), sessionBody(s, "b")
	legacy := s.register(t, "a")
	if _, exists := legacy["session_token"]; exists {
		t.Fatal("legacy registration returned a session")
	}
	token := activateSession(t, s, "a", "")
	other := activateSession(t, s, "b", "")
	row := sessionBinding(t, s, "a")
	sum := sha256.Sum256([]byte(token))
	if row.SessionTokenHash != hex.EncodeToString(sum[:]) {
		t.Fatal("expected only a digest on disk")
	}
	expectStatus(t, router, token, "POST", sessionBeatPath, b, 403)
	expectStatus(t, router, other, "POST", sessionBeatPath, a, 403)
	expectStatus(t, router, testAdminToken, "POST", sessionBeatPath, a, 403)
	expectStatus(t, router, legacy["node_token"].(string), "POST", sessionBeatPath, a, 403)
	expectStatus(t, router, token, "GET", "/licenses", nil, 401)
	expectStatus(t, router, token, "POST", "/node-capabilities", gin.H{}, 403)
	product := doJSON(t, router, "POST", "/products", gin.H{"name": "another"}).Data.(map[string]any)["id"]
	doJSON(t, router, "POST", "/products/versions", gin.H{"product_id": product, "version_code": "1.0.0", "release_method": 0})
	cross := sessionBody(s, "a")
	cross["product_id"] = product
	expectStatus(t, router, token, "POST", sessionBeatPath, cross, 403)
	proof := sessionBody(s, "a")
	proof["request_session"], proof["license_key"] = true, s.licenseKey
	expectStatus(t, router, "", "POST", "/access/register", proof, 409)
	expectStatus(t, router, other, "POST", "/access/register", proof, 409)
	expectStatus(t, router, token, "POST", sessionBeatPath, proof, 400)
	first := doJSONWithToken(t, router, token, "POST", sessionBeatPath, a)
	next := activateSession(t, s, "a", token)
	expectStatus(t, router, token, "POST", sessionBeatPath, a, 403)
	expectStatus(t, router, next, "POST", sessionBeatPath, a, 200)
	expectStatus(t, router, other, "POST", sessionBeatPath, b, 200)
	for _, v := range []any{row, first, doJSON(t, router, "GET", "/licenses", nil), doJSON(t, router, "GET", "/nodes", nil), doJSON(t, router, "GET", "/audit-logs", nil), log.String()} {
		encoded, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{token, next, other, row.SessionTokenHash} {
			if strings.Contains(string(encoded), secret) {
				t.Fatal("access session leaked in logs, read API, or heartbeat")
			}
		}
	}
}

func TestAccessSessionRefreshAndRestart(t *testing.T) {
	s := newSimpleProductScenario(t, 2, 1)
	t.Setenv("NEXUS_CONTROL_ENABLED", "false")
	token := activateSession(t, s, "a", "")
	other := activateSession(t, s, "b", "")
	a, b := sessionBody(s, "a"), sessionBody(s, "b")
	before := sessionBinding(t, s, "a")
	if before.ControlTokenHash != "" {
		t.Fatal("control unexpectedly enabled")
	}
	payload, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	status := make(chan int, 12)
	for range cap(status) {
		go func() {
			req := httptest.NewRequest("POST", sessionBeatPath, bytes.NewReader(payload))
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			s.router.ServeHTTP(rec, req)
			status <- rec.Code
		}()
	}
	for range cap(status) {
		if code := <-status; code != 200 {
			t.Fatalf("concurrent heartbeat status %d", code)
		}
	}
	beat := doJSONWithToken(t, s.router, token, "POST", sessionBeatPath, a).Data.(map[string]any)
	expires, err := time.Parse(time.RFC3339Nano, beat["session_expires_at"].(string))
	after := sessionBinding(t, s, "a")
	if err != nil || expires.UnixNano() != after.SessionExpiresNS || after.SessionExpiresNS <= before.SessionExpiresNS || after.SessionTokenHash != before.SessionTokenHash {
		t.Fatal("failed to extend same session")
	}
	bBefore := sessionBinding(t, s, "b")
	expectStatus(t, s.router, other, "POST", sessionBeatPath, b, 409)
	if sessionBinding(t, s, "b").SessionExpiresNS != bBefore.SessionExpiresNS {
		t.Fatal("rejected heartbeat refreshed a session")
	}

	// Reopen the same file with fresh service and in-memory state.
	var path string
	if err := global.DB.Raw("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path).Error; err != nil || path == "" {
		t.Fatal("cannot find temporary database")
	}
	conn, err := global.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	global.DB, err = base.InitDatabaseSqlite(global.DBConnectConfig{DBPath: path})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := global.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	base.AutoMigrate(global.DB)
	monitor.GlobalStat = monitor.NewOnlineStat()
	monitor.GlobalMonitor = monitor.NewMonitor(monitor.GlobalStat)
	s.router = defaultRoutes(t)
	expectStatus(t, s.router, token, "POST", sessionBeatPath, a, 200)

	revoke := gin.H{"node_id": s.nodes["a"], "license_id": s.licenseID}
	expectStatus(t, s.router, token, "DELETE", "/node-bindings/session", revoke, 401)
	doJSON(t, s.router, "DELETE", "/node-bindings/session", revoke)
	doJSON(t, s.router, "DELETE", "/node-bindings/session", revoke)
	expectStatus(t, s.router, token, "POST", sessionBeatPath, a, 403)
	expectStatus(t, s.router, other, "POST", sessionBeatPath, b, 200)
	if err := global.DB.Model(&bBefore).UpdateColumn("session_expires_ns", time.Now().Add(-time.Second).UnixNano()).Error; err != nil {
		t.Fatal(err)
	}
	expectStatus(t, s.router, other, "POST", sessionBeatPath, b, 403)
	replacement := activateSession(t, s, "b", "")
	expectStatus(t, s.router, replacement, "POST", sessionBeatPath, b, 200)
	if row := sessionBinding(t, s, "a"); row.Status != 1 || row.SessionTokenHash != "" {
		t.Fatal("revocation broke binding or kept live session")
	}
}

func TestAccessSessionInvalidation(t *testing.T) {
	s := newSimpleProductScenario(t, 1, 1)
	t.Setenv("NEXUS_CONTROL_ENABLED", "false")
	a := sessionBody(s, "a")
	token := activateSession(t, s, "a", "")
	license := "/licenses/" + uintString(s.licenseID)
	product := "/products/" + uintString(s.productID)
	node := "/nodes/" + uintString(s.nodes["a"])
	post := func(path string) { doJSON(t, s.router, "POST", path, gin.H{}) }
	renew := func(extra int) { doJSON(t, s.router, "POST", license+"/renew", gin.H{"extra_hours": extra}) }
	beat := func(code int) { t.Helper(); expectStatus(t, s.router, token, "POST", sessionBeatPath, a, code) }
	reset := func() {
		t.Helper()
		beat(403)
		token = activateSession(t, s, "a", "")
		beat(200)
	}
	beat(200)
	doJSON(t, s.router, "PATCH", node, gin.H{"device_code": "a"})
	beat(200)
	doJSON(t, s.router, "PATCH", node, gin.H{"device_code": "replacement"})
	expectStatus(t, s.router, token, "POST", sessionBeatPath, sessionBody(s, "replacement"), 403)
	doJSON(t, s.router, "PATCH", node, gin.H{"device_code": "a"})
	reset()
	doJSON(t, s.router, "PATCH", license, gin.H{"feature_mask": "premium"})
	snapshot := doJSONWithToken(t, s.router, token, "POST", sessionBeatPath, a).Data.(map[string]any)
	if snapshot["feature_mask"] != "premium" || snapshot["entitlement_version"] == nil {
		t.Fatal("missing session entitlement snapshot")
	}
	renew(24)
	beat(200)
	post(license + "/revoke")
	beat(403)
	post(license + "/restore")
	reset()
	post(node + "/ban")
	post(node + "/unban")
	reset()
	post(node + "/force-offline")
	post(node + "/restore-online")
	reset()
	doJSON(t, s.router, "PATCH", product, gin.H{"status": 2})
	doJSON(t, s.router, "PATCH", product, gin.H{"status": 1})
	reset()
	renew(-49)
	renew(24)
	reset()
	// Natural expiry followed by a purchase without an intervening heartbeat.
	if err := global.DB.Model(&model.License{}).Where("id = ?", s.licenseID).Update("expired_at", time.Now().Add(-time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	renew(24)
	reset()
	doJSON(t, s.router, "DELETE", "/node-bindings", gin.H{"node_id": s.nodes["a"], "license_id": s.licenseID})
	s.register(t, "a")
	reset()
	doJSON(t, s.router, "DELETE", node, nil)
	s.register(t, "a")
	reset()
}

func TestAccessSessionRollback(t *testing.T) {
	s := newSimpleProductScenario(t, 1, 1)
	token := activateSession(t, s, "a", "")
	a := sessionBody(s, "a")
	before := sessionBinding(t, s, "a")
	exec := func(sql string) {
		t.Helper()
		if err := global.DB.Exec(sql).Error; err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TRIGGER block_beat BEFORE UPDATE OF last_seen_at ON node BEGIN SELECT RAISE(ABORT,'test'); END")
	expectStatus(t, s.router, token, "POST", sessionBeatPath, a, 500)
	if sessionBinding(t, s, "a").SessionExpiresNS != before.SessionExpiresNS {
		t.Fatal("failed write extended session")
	}
	exec("DROP TRIGGER block_beat")
	exec("CREATE TRIGGER block_session_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT,'test'); END")
	expectStatus(t, s.router, testAdminToken, "DELETE", "/node-bindings/session", gin.H{"node_id": s.nodes["a"], "license_id": s.licenseID}, 500)
	expectStatus(t, s.router, token, "POST", sessionBeatPath, a, 200)
	expectStatus(t, s.router, token, "POST", "/access/register", gin.H{"device_code": "a", "product_id": s.productID, "version_code": "1.0.0", "license_key": s.licenseKey, "request_session": true}, 500)
	expectStatus(t, s.router, token, "POST", sessionBeatPath, a, 200)
}
