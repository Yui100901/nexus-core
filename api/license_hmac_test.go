package api

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"nexus-core/global"
	"nexus-core/persistence/base"
	"nexus-core/persistence/model"
)

func TestLicenseHMACIssuanceAndAccess(t *testing.T) {
	t.Setenv("NEXUS_LICENSE_HMAC_FILE", filepath.Join(t.TempDir(), "license.key"))
	s := newSimpleProductScenario(t, 2, 1)
	// The scenario was created on a pre-upgrade database.
	if err := base.EnableLicenseHMAC(global.DB); err != nil {
		t.Fatal(err)
	}
	params := gin.H{"product_id": s.productID, "validity_hours": 24}
	one := doJSON(t, s.router, "POST", "/licenses", params).Data.(map[string]any)
	params["count"] = 101
	many := doJSON(t, s.router, "POST", "/licenses/batch", params).Data.([]any)
	if len(many) != 101 {
		t.Fatal("expected multiple insertion batches")
	}
	keys := map[uint]string{s.licenseID: s.licenseKey}
	for _, item := range append(many, one) {
		row := item.(map[string]any)
		key := row["license_key"].(string)
		if len(key) != 32 || row["license_key_hint"] != "****"+key[len(key)-4:] {
			t.Fatal("bad issuance response")
		}
		keys[uint(row["id"].(float64))] = key
	}
	var rows []model.License
	if err := global.DB.Find(&rows).Error; err != nil || len(rows) != 103 {
		t.Fatalf("persisted count %d: %v", len(rows), err)
	}
	for _, row := range rows {
		key := keys[row.ID]
		if key == "" || strings.Contains(row.LicenseKey, key) || !strings.HasPrefix(row.LicenseKey, "hmac1:") {
			t.Fatal("unexpected persisted credential")
		}
	}
	expectStatus(t, s.router, testAdminToken, "POST", "/licenses/lookup", gin.H{"license_key": rows[0].LicenseKey}, 404)
	for _, id := range []uint{s.licenseID, uint(one["id"].(float64)), uint(many[100].(map[string]any)["id"].(float64))} {
		s.licenseID, s.licenseKey = id, keys[id]
		hint := "****" + s.licenseKey[len(s.licenseKey)-4:]
		got := doJSON(t, s.router, "POST", "/licenses/lookup", gin.H{"license_key": s.licenseKey}).Data.(map[string]any)
		if got["id"] != float64(id) || got["license_key_hint"] != hint || got["license_key"] != nil {
			t.Fatal("lookup or redaction failed")
		}
		entries := doJSON(t, s.router, "GET", "/licenses?license_key_suffix="+hint[4:], nil).Data.([]any)
		found := false
		for _, entry := range entries {
			if entry.(map[string]any)["id"] == float64(id) {
				found = true
			}
		}
		if !found {
			t.Fatal("missing suffix match")
		}
		if s.register(t, "hmac-device")["license_key_hint"] != hint {
			t.Fatal("registration exposed wrong hint")
		}
		if status, _, err := s.heartbeatRaw("hmac-device"); status != 200 || err != nil {
			t.Fatalf("key heartbeat failed: %d %v", status, err)
		}
		token := activateSession(t, s, "hmac-device", "")
		expectStatus(t, s.router, token, "POST", sessionBeatPath, sessionBody(s, "hmac-device"), 200)
		doJSON(t, s.router, "DELETE", "/licenses/"+uintString(id), nil)
		archive := doJSON(t, s.router, "GET", "/license-cleanups/archived?license_id="+uintString(id), nil).Data.([]any)
		if len(archive) != 1 || archive[0].(map[string]any)["license_key_hint"] != hint {
			t.Fatal("incorrect archive hint")
		}
	}
}
