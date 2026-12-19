package api

import (
	"net/http"
	"testing"
)

func TestRenewalOperationIDAcrossRoutes(t *testing.T) {
	s := newSimpleProductScenario(t, 1, 1)
	path := "/licenses/" + uintString(s.licenseID)
	payload := map[string]any{"extra_hours": 6, "operation_id": "renewal-a"}
	doJSON(t, s.router, http.MethodPost, path+"/renew", payload)
	payload["id"] = s.licenseID
	doJSON(t, s.router, http.MethodPost, "/license/renewLicense", payload)
	payload["extra_hours"] = 7
	if status, _, err := doJSONRaw(s.router, http.MethodPost, path+"/renew", payload); err != nil || status != http.StatusConflict {
		t.Fatalf("expected conflict, status=%d err=%v", status, err)
	}
	payload["operation_id"] = "bad value"
	if status, _, err := doJSONRaw(s.router, http.MethodPost, path+"/renew", payload); err != nil || status != http.StatusBadRequest {
		t.Fatalf("expected bad operation id, status=%d err=%v", status, err)
	}
	res := doJSON(t, s.router, http.MethodGet, path, nil)
	if got := res.Data.(map[string]any)["validity_hours"]; got != float64(30) {
		t.Fatalf("expected 30 hours, got %v", got)
	}
}
