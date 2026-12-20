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

func TestLicenseOperationResponses(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "REST"
		if legacy {
			name = "compatibility"
		}
		t.Run(name, func(t *testing.T) {
			s := newSimpleProductScenario(t, 1, 1)
			s.register(t, "operation-text")
			id := uintString(s.licenseID)
			path := "/licenses/" + id
			check := func(method, route, oldRoute string, body map[string]any, want string) {
				t.Helper()
				if legacy {
					method, route = "POST", "/license/"+oldRoute
					body["id"] = s.licenseID
				}
				status, res, err := doJSONRaw(s.router, method, route, body)
				if err != nil || status != 200 || res.Code != 200 || res.Message != "ok" || res.Data != want {
					t.Fatalf("%s %s: status=%d code=%d message=%q data=%v err=%v", method, route, status, res.Code, res.Message, res.Data, err)
				}
			}
			check("POST", path+"/renew", "renewLicense", map[string]any{"extra_hours": 6, "operation_id": "only-renewal"}, "renew success")
			check("DELETE", path+"/bindings", "cleanLicenseBindings", map[string]any{}, "bindings cleared")
			if status, _, err := s.heartbeatRaw("operation-text"); err != nil || status == 200 {
				t.Fatal("binding still usable after clearing")
			}
			if s.register(t, "replacement")["binding_established"] != true {
				t.Fatal("clearing did not release the binding")
			}
			check("DELETE", path, "deleteLicense", map[string]any{}, "license archived")
			expectStatus(t, s.router, testAdminToken, "GET", path, nil, 404)
			history := doJSON(t, s.router, "GET", "/license-cleanups/archived/"+id+"/renewals", nil).Data.([]any)
			if len(history) != 1 || history[0].(map[string]any)["operation_id"] != "only-renewal" {
				t.Fatal("unexpected renewal history")
			}
		})
	}
}
