package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nexus-core/global"
	"nexus-core/monitor"
	"nexus-core/persistence/model"

	"github.com/gin-gonic/gin"
)

func TestInitialFeatureMaskAPI(t *testing.T) {
	s := newSimpleProductScenario(t, 2, 1)
	want := map[uint]string{s.licenseID: ""} // Existing caller omitted feature_mask.
	for _, tc := range []struct {
		path string
		mask string
	}{
		{"/licenses", "tier.pro"}, {"/licenses/batch", "团队,导出"},
		{"/license/createLicense", strings.Repeat("版", 255)}, {"/licenses", ""},
	} {
		payload := gin.H{"product_id": s.productID, "validity_hours": 24, "feature_mask": tc.mask}
		if tc.path == "/licenses/batch" {
			payload["count"] = 2
		}
		res := doJSON(t, s.router, "POST", tc.path, payload)
		items := []any{res.Data}
		if tc.path == "/licenses/batch" {
			items = res.Data.([]any)
			if len(items) != 2 {
				t.Fatal("incomplete batch")
			}
		}
		for _, raw := range items {
			row := raw.(map[string]any)
			id := uint(row["id"].(float64))
			want[id] = tc.mask
			detail := doJSON(t, s.router, "GET", "/licenses/"+uintString(id), nil).Data.(map[string]any)
			reg := doJSONWithToken(t, s.router, "", "POST", "/access/register", gin.H{
				"product_id": s.productID, "device_code": "initial-" + uintString(id),
				"license_key": row["license_key"], "version_code": "1.0.0",
			}).Data.(map[string]any)
			if detail["license_key"] != nil || reg["license_key"] != nil ||
				row["feature_mask"] != tc.mask || detail["feature_mask"] != tc.mask || reg["feature_mask"] != tc.mask {
				t.Fatalf("incorrect initial entitlement for %s", tc.path)
			}
			var audit model.AuditLog
			if err := global.DB.Where("resource_type='license' AND resource_id=? AND action='create'", id).First(&audit).Error; err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if json.Unmarshal(audit.Data, &fields) != nil || fields["feature_mask"] != tc.mask || strings.Contains(string(audit.Data), row["license_key"].(string)) {
				t.Fatal("missing or sensitive entitlement audit")
			}
		}
	}
	for _, invalid := range []any{nil, 1, []string{"pro"}, " pro", "a\nb", "x\x00", strings.Repeat("版", 256)} {
		for _, path := range []string{"/licenses", "/license/createLicense", "/licenses/batch"} {
			payload := gin.H{"product_id": s.productID, "validity_hours": 24, "feature_mask": invalid}
			if path == "/licenses/batch" {
				payload["count"] = 2
			}
			expectStatus(t, s.router, testAdminToken, "POST", path, payload, 400)
		}
		expectStatus(t, s.router, testAdminToken, "PATCH", "/licenses/"+uintString(s.licenseID), gin.H{"feature_mask": invalid}, 400)
	}
	items := doJSON(t, s.router, "GET", "/licenses", nil).Data.([]any)
	if len(items) != len(want) {
		t.Fatal("unexpected license count after invalid input")
	}
	for _, item := range items {
		row := item.(map[string]any)
		mask, ok := want[uint(row["id"].(float64))]
		if !ok || row["license_key"] != nil || row["feature_mask"] != mask {
			t.Fatal("unexpected features or sensitive data in license list")
		}
	}
}

func TestHeartbeatEntitlementSnapshot(t *testing.T) {
	s := newSimpleProductScenario(t, 2, 1)
	t.Setenv("NEXUS_CONTROL_ENABLED", "false")
	path := "/licenses/" + uintString(s.licenseID)
	first := s.register(t, "same-device")
	second := doJSON(t, s.router, "POST", "/licenses", gin.H{"product_id": s.productID, "feature_mask": "other", "validity_hours": 72}).Data.(map[string]any)
	otherKey := second["license_key"].(string)
	otherID := uint(second["id"].(float64))
	request := func(key string) gin.H {
		return gin.H{"product_id": s.productID, "device_code": "same-device", "version_code": "1.0.0", "license_key": key}
	}
	doJSONWithToken(t, s.router, "", "POST", "/access/register", request(otherKey))

	start := func() *httptest.Server {
		router := NewServer()
		NewAccessController().RegisterRoutes(router)
		server := httptest.NewServer(router)
		t.Cleanup(server.Close)
		return server
	}
	server := start()
	beat := func(key string, id uint, want string) map[string]any {
		t.Helper()
		body, err := json.Marshal(request(key))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := server.Client().Post(server.URL+"/access/heartbeat", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var result CommonResponse
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("heartbeat returned %d (%v)", resp.StatusCode, err)
		}
		data := result.Data.(map[string]any)
		if data["feature_mask"] != want || data["license_id"] != float64(id) || data["product_id"] != float64(s.productID) ||
			data["node_id"] != first["node_id"] || data["online"] != true || data["pending_control"] == nil || data["expired_at"] == nil ||
			data["entitlement_version"].(float64) < 1 || data["license_key"] != nil {
			t.Fatal("inconsistent or sensitive heartbeat snapshot")
		}
		return data
	}
	previous := beat(s.licenseKey, s.licenseID, "")
	if previous["entitlement_version"] != first["entitlement_version"] || previous["expired_at"] != first["expired_at"] {
		t.Fatal("registration and first heartbeat disagree")
	}
	for _, mask := range []string{"pro", "basic", ""} {
		doJSON(t, s.router, "PATCH", path, gin.H{"feature_mask": mask})
		now := beat(s.licenseKey, s.licenseID, mask)
		if now["entitlement_version"].(float64) <= previous["entitlement_version"].(float64) ||
			beat(s.licenseKey, s.licenseID, mask)["entitlement_version"] != now["entitlement_version"] {
			t.Fatal("entitlement revision did not reflect committed changes")
		}
		beat(otherKey, otherID, "other")
		previous = now
	}
	if err := global.DB.Exec("CREATE TRIGGER feature_audit_failure BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT,'audit unavailable'); END").Error; err != nil {
		t.Fatal(err)
	}
	expectStatus(t, s.router, testAdminToken, "PATCH", path, gin.H{"feature_mask": "rollback"}, 500)
	if err := global.DB.Exec("DROP TRIGGER feature_audit_failure").Error; err != nil {
		t.Fatal(err)
	}
	if beat(s.licenseKey, s.licenseID, "")["entitlement_version"] != previous["entitlement_version"] {
		t.Fatal("failed update advanced the entitlement version")
	}
	doJSON(t, s.router, "POST", path+"/renew", gin.H{"extra_hours": 24})
	renewed := beat(s.licenseKey, s.licenseID, "")
	if renewed["expired_at"] == previous["expired_at"] || renewed["entitlement_version"].(float64) <= previous["entitlement_version"].(float64) {
		t.Fatal("renewal did not advance the snapshot")
	}
	// Restart the HTTP service and reset ephemeral seat data, retaining only the database.
	server.Close()
	monitor.GlobalStat = monitor.NewOnlineStat()
	monitor.GlobalMonitor = monitor.NewMonitor(monitor.GlobalStat)
	server = start()
	if beat(s.licenseKey, s.licenseID, "")["entitlement_version"] != renewed["entitlement_version"] {
		t.Fatal("version changed on restart")
	}
	doJSON(t, s.router, "POST", path+"/revoke", nil)
	if code, res, err := doJSONRaw(s.router, "POST", "/access/heartbeat", request(s.licenseKey)); err != nil || code != 403 || res.Data != nil {
		t.Fatal("revoked license must not return an entitlement")
	}
	beat(otherKey, otherID, "other")
}

func TestRejectedHeartbeatHasNoEntitlements(t *testing.T) {
	s := newSimpleProductScenario(t, 2, 1)
	path := "/licenses/" + uintString(s.licenseID)
	doJSON(t, s.router, "PATCH", path, gin.H{"feature_mask": "premium"})
	reg := s.register(t, "feature-device")
	s.register(t, "waiting-device")
	check := func(code int, device string) {
		t.Helper()
		status, out, err := s.heartbeatRaw(device)
		if err != nil || status != code || (code != 200 && out.Data != nil) {
			t.Fatalf("heartbeat status %d, expected %d without rejected snapshot", status, code)
		}
	}
	check(200, "feature-device")
	check(409, "waiting-device")
	product := "/products/" + uintString(s.productID)
	doJSON(t, s.router, "PATCH", product, gin.H{"status": 2})
	check(403, "feature-device")
	doJSON(t, s.router, "PATCH", product, gin.H{"status": 1})
	doJSON(t, s.router, "DELETE", "/node-bindings", gin.H{"license_id": s.licenseID, "node_id": reg["node_id"]})
	check(409, "feature-device")
	check(200, "waiting-device")
	doJSON(t, s.router, "POST", path+"/renew", gin.H{"extra_hours": -25})
	check(409, "waiting-device")
}
