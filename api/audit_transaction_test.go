package api

import (
	"bytes"
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"nexus-core/global"
	"nexus-core/monitor"
	"nexus-core/persistence/model"

	"github.com/gin-gonic/gin"
)

func TestIssuanceAuditAtomicityAPI(t *testing.T) {
	s := newSimpleProductScenario(t, 2, 1)
	db := global.DB
	// Abort the second batch audit even though the first insert succeeded.
	for _, batch := range []bool{false, true} {
		condition, path := "", "/licenses"
		input := gin.H{"product_id": s.productID, "validity_hours": 24, "feature_mask": "pro", "remark": "sensitive-note"}
		if batch {
			condition = " AND (SELECT count(*) FROM audit_log WHERE resource_type='license' AND action='create') = 2"
			path = "/licenses/batch"
			input["count"] = 2
		}
		if err := db.Exec("CREATE TRIGGER reject_audit BEFORE INSERT ON audit_log WHEN NEW.resource_type='license'" + condition + " BEGIN SELECT RAISE(ABORT,'audit unavailable'); END").Error; err != nil {
			t.Fatal(err)
		}
		status, response, err := doJSONRaw(s.router, "POST", path, input)
		if err != nil || status != 500 || response.Data != nil {
			t.Fatalf("failed issuance returned data or wrong status %d: %v", status, err)
		}
		if err := db.Exec("DROP TRIGGER reject_audit").Error; err != nil {
			t.Fatal(err)
		}
		var rows, audits int64
		if err := db.Unscoped().Model(&model.License{}).Count(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&model.AuditLog{}).Where("resource_type='license' AND action='create'").Count(&audits).Error; err != nil {
			t.Fatal(err)
		}
		if rows != 1 || audits != 1 {
			t.Fatalf("left partial rows: licenses=%d audits=%d", rows, audits)
		}
	}
	body := bytes.NewBufferString(`{"product_id":` + uintString(s.productID) + `,"validity_hours":24}`)
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequestWithContext(ctx, "POST", "/licenses", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+testAdminToken)
	cancel()
	rec := httptest.NewRecorder()
	s.router.ServeHTTP(rec, req)
	if rec.Code == 200 || strings.Contains(rec.Body.String(), "license_key") {
		t.Fatal("canceled issuance disclosed a key")
	}

	data := doJSON(t, s.router, "POST", "/licenses/batch", gin.H{"product_id": s.productID, "validity_hours": 24, "count": 2, "remark": "sensitive-note"}).Data.([]any)
	var logs []model.AuditLog
	if err := db.Where("resource_type='license' AND action='create'").Order("id").Find(&logs).Error; err != nil {
		t.Fatal(err)
	}
	if len(logs) != 3 || len(data) != 2 {
		t.Fatal("retry did not issue two audited licenses")
	}
	for i, item := range data {
		row := item.(map[string]any)
		log := logs[i+1]
		if log.Operator != "admin" || log.CreatedAt.IsZero() || log.ResourceID != uint(row["id"].(float64)) || strings.Contains(string(log.Data), row["license_key"].(string)) || strings.Contains(string(log.Data), "sensitive-note") {
			t.Fatal("invalid or sensitive issue audit")
		}
	}
}

func TestAuditFailurePreservesAccessAPI(t *testing.T) {
	s := newSimpleProductScenario(t, 2, 1)
	s.register(t, "audit-device")
	if code, _, err := s.heartbeatRaw("audit-device"); err != nil || code != 200 {
		t.Fatal("heartbeat failed")
	}
	version := doJSON(t, s.router, "POST", "/products/versions", gin.H{"product_id": s.productID, "version_code": "2.0", "release_method": 0}).Data.(map[string]any)
	db := global.DB
	if err := db.Exec("CREATE TRIGGER reject_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT,'audit unavailable'); END").Error; err != nil {
		t.Fatal(err)
	}
	node := "/nodes/" + uintString(s.nodes["audit-device"])
	for _, tc := range []struct {
		method, path string
		payload      any
	}{
		{"POST", "/products", gin.H{"name": "reserved"}},
		{"POST", "/products/min-supported-version", gin.H{"product_id": s.productID, "version_id": version["id"]}},
		{"POST", node + "/ban", nil}, {"POST", node + "/force-offline", nil},
		{"PATCH", node, gin.H{"device_code": "renamed"}},
		{"DELETE", "/licenses/" + uintString(s.licenseID), nil},
	} {
		expectStatus(t, s.router, testAdminToken, tc.method, tc.path, tc.payload, 500)
		if monitor.GlobalStat.CountByLicense(s.licenseID) != 1 {
			t.Fatalf("%s released an existing seat", tc.path)
		}
	}
	if err := db.Exec("DROP TRIGGER reject_audit").Error; err != nil {
		t.Fatal(err)
	}
	if code, _, err := s.heartbeatRaw("audit-device"); err != nil || code != 200 {
		t.Fatal("failed operations changed effective access")
	}
	doJSON(t, s.router, "POST", "/products", gin.H{"name": "reserved"})
	doJSON(t, s.router, "POST", "/products/min-supported-version", gin.H{"product_id": s.productID, "version_id": version["id"]})
	doJSON(t, s.router, "POST", node+"/ban", nil)
	if monitor.GlobalStat.CountByLicense(s.licenseID) != 0 {
		t.Fatal("successful ban retained seat")
	}
}
