package api

import (
	"net/http"
	"strings"
	"testing"
)

func TestProductStatusAPITransitions(t *testing.T) {
	s := newSimpleProductScenario(t, 2, 1)
	path := "/products/" + uintString(s.productID)
	s.register(t, "known-device")
	check := func(method, url string, body any, want int) CommonResponse {
		t.Helper()
		status, response, err := doJSONRaw(s.router, method, url, body)
		if err != nil || status != want {
			t.Fatalf("%s %s: got %d, want %d (%v)", method, url, status, want, err)
		}
		return response
	}
	patch := func(status int) {
		t.Helper()
		data := check(http.MethodPatch, path, map[string]any{"status": status}, 200).Data.(map[string]any)
		if int(data["status"].(float64)) != status {
			t.Fatal("status not persisted")
		}
	}
	for _, invalid := range []any{0, -1, 4, "1", 1.5} {
		check(http.MethodPatch, path, map[string]any{"status": invalid, "name": "bad"}, 400)
	}
	current := check(http.MethodGet, path, nil, 200).Data.(map[string]any)
	if current["status"] != float64(1) || current["name"] == "bad" {
		t.Fatal("invalid change persisted")
	}
	access := func(endpoint, device string, want int) string {
		t.Helper()
		return check(http.MethodPost, "/access/"+endpoint, map[string]any{
			"product_id": s.productID, "device_code": device, "license_key": s.licenseKey, "version_code": "1.0.0",
		}, want).Message
	}
	for _, state := range []struct {
		status int
		reason string
	}{{2, "product disabled"}, {3, "product deprecated"}} {
		access("heartbeat", "known-device", 200)
		patch(state.status)
		list := check(http.MethodGet, "/products?status="+uintString(uint(state.status)), nil, 200).Data.([]any)
		if len(list) != 1 || list[0].(map[string]any)["id"] != float64(s.productID) {
			t.Fatal("status filter disagrees with product detail")
		}
		for _, why := range []string{access("register", "new-device", 403), access("register", "known-device", 403), access("heartbeat", "known-device", 403)} {
			if !strings.Contains(why, state.reason) {
				t.Fatalf("unexpected rejection: %s", why)
			}
		}
		patch(1)
		access("heartbeat", "known-device", 200)
		access("register", "known-device", 200)
	}
	access("register", "new-device", 200)
	events := check(http.MethodGet, "/audit-logs?resource_type=product&action=update", nil, 200).Data.([]any)
	if len(events) != 4 {
		t.Fatalf("expected four transitions, got %d events", len(events))
	}
	for _, item := range events {
		event := item.(map[string]any)
		payload := event["data"].(map[string]any)
		if payload["status"] == nil || payload["previous_status"] == nil || event["operator"] == "" {
			t.Fatal("missing transition details")
		}
	}
}
