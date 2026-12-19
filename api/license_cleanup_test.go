package api

import (
	"strings"
	"testing"
	"time"

	"nexus-core/global"
	"nexus-core/monitor"
	"nexus-core/persistence/model"

	"github.com/gin-gonic/gin"
)

func TestLicenseCleanupAPI(t *testing.T) {
	s := newSimpleProductScenario(t, 2, 1)
	token := activateSession(t, s, "archive-node", "")
	expectStatus(t, s.router, token, "POST", sessionBeatPath, sessionBody(s, "archive-node"), 200)
	db := global.DB
	id := uintString(s.licenseID)
	call := func(method, path string, payload any) any { return doJSON(t, s.router, method, path, payload).Data }
	const preview = "/license-cleanups/preview"
	const execute = "/license-cleanups/invalid"
	const compatibility = "/license/cleanInvalidLicense"
	const archive = "/license-cleanups/archived"
	renew := gin.H{"operation_id": "order-123", "extra_hours": 2}
	call("POST", "/licenses/"+id+"/renew", renew)
	if err := db.Model(&model.License{}).Where("id = ?", s.licenseID).Update("expired_at", time.Now().Add(-time.Hour)).Error; err != nil {
		t.Fatal(err)
	}
	other := call("POST", "/licenses", gin.H{"product_id": s.productID, "validity_hours": 24}).(map[string]any)
	call("POST", "/licenses/"+uintString(uint(other["id"].(float64)))+"/revoke", nil)
	for _, bad := range []gin.H{{"all_products": true}, {"cutoff": time.Now()}, {"product_id": s.productID, "all_products": true, "cutoff": time.Now()}, {"all_products": true, "cutoff": time.Now().Add(time.Hour)}} {
		expectStatus(t, s.router, testAdminToken, "POST", preview, bad, 400)
	}
	expectStatus(t, s.router, testAdminToken, "DELETE", execute, nil, 400)
	expectStatus(t, s.router, testAdminToken, "POST", compatibility, nil, 400)
	expectStatus(t, s.router, testAdminToken, "DELETE", execute, gin.H{"preview_id": "unknown", "confirm": true}, 409)
	o := gin.H{"cutoff": time.Now(), "all_products": true}
	p := call("POST", preview, o).(map[string]any)
	if p["expired"] != float64(1) || p["revoked"] != float64(0) {
		t.Fatal("revoked licenses included by default")
	}
	o["include_revoked"] = true
	p = call("POST", preview, o).(map[string]any)
	if p["revoked"] != float64(1) || p["expired"] != float64(1) || p["include_revoked"] != true {
		t.Fatal("incorrect scope")
	}
	expectStatus(t, s.router, testAdminToken, "DELETE", execute, gin.H{"preview_id": p["preview_id"]}, 400)
	confirm := gin.H{"preview_id": p["preview_id"], "confirm": true}
	if err := db.Exec("CREATE TRIGGER reject_cleanup BEFORE INSERT ON audit_log WHEN NEW.action='clean_invalid' AND (SELECT COUNT(*) FROM audit_log WHERE action='clean_invalid') = 1 BEGIN SELECT RAISE(ABORT,'audit unavailable'); END").Error; err != nil {
		t.Fatal(err)
	}
	code, res, err := doJSONRaw(s.router, "DELETE", execute, confirm)
	if err != nil || code != 500 || res.Data.(map[string]any)["failed"] != float64(2) || strings.Contains(res.Message, "audit unavailable") {
		t.Fatal("cleanup failure was not reported safely")
	}
	if monitor.GlobalStat.CountByLicense(s.licenseID) != 1 || len(call("GET", archive, nil).([]any)) != 0 {
		t.Fatal("failed cleanup changed seats or archive")
	}
	var binding model.NodeLicenseBinding
	if err := db.Where("license_id = ?", s.licenseID).First(&binding).Error; err != nil || binding.ControlTokenHash == "" || binding.SessionTokenHash == "" || binding.SessionExpiresNS == 0 {
		t.Fatal("lost binding or token during rollback")
	}
	if err := db.Exec("DROP TRIGGER reject_cleanup").Error; err != nil {
		t.Fatal(err)
	}
	if call("POST", compatibility, confirm).(map[string]any)["processed"] != float64(2) || call("DELETE", execute, confirm).(map[string]any)["skipped"] != float64(2) {
		t.Fatal("retry did not process exactly one batch")
	}
	if monitor.GlobalStat.CountByLicense(s.licenseID) != 0 {
		t.Fatal("seat not released")
	}
	if err := db.Unscoped().First(&binding, binding.ID).Error; err != nil || !binding.DeletedAt.Valid || binding.ControlTokenHash != "" || binding.SessionTokenHash != "" || binding.SessionExpiresNS != 0 {
		t.Fatal("binding or token still usable")
	}
	expectStatus(t, s.router, token, "POST", sessionBeatPath, sessionBody(s, "archive-node"), 403)
	expectStatus(t, s.router, testAdminToken, "POST", "/licenses/"+id+"/renew", renew, 404)
	expectStatus(t, s.router, testAdminToken, "POST", "/licenses/"+id+"/restore", nil, 404)
	history := call("GET", archive+"?license_id="+id, nil).([]any)
	if len(history) != 1 || history[0].(map[string]any)["license_key"] != nil || history[0].(map[string]any)["id"] != float64(s.licenseID) {
		t.Fatal("incorrect archive or raw key returned")
	}
	events := call("GET", archive+"/"+id+"/renewals", nil).([]any)
	if len(events) != 1 || events[0].(map[string]any)["operation_id"] != "order-123" {
		t.Fatal("lost renewal operation")
	}
	for _, action := range []string{"renew", "clean_invalid"} {
		logs := call("GET", "/audit-logs?resource_type=license&resource_id="+id+"&action="+action, nil).([]any)
		if len(logs) != 1 {
			t.Fatalf("%s audit missing or repeated", action)
		}
	}
	if code, _, _ := s.heartbeatRaw("archive-node"); code == 200 {
		t.Fatal("archived key acquired seat")
	}
	replacement := call("POST", "/licenses", gin.H{"product_id": s.productID, "validity_hours": 24}).(map[string]any)
	if replacement["license_key"] == s.licenseKey || replacement["id"] == float64(s.licenseID) {
		t.Fatal("reissued old key or identity")
	}
	s.licenseKey = replacement["license_key"].(string)
	if code, _, _ := s.heartbeatRaw("archive-node"); code == 200 {
		t.Fatal("new key inherited a binding")
	}
	if s.register(t, "archive-node")["binding_established"] != true {
		t.Fatal("replacement did not register a fresh binding")
	}
}
