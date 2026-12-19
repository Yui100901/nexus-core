package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestAccessFailureContract(t *testing.T) {
	s := newSimpleProductScenario(t, 2, 1)
	license := "/licenses/" + uintString(s.licenseID)
	product := "/products/" + uintString(s.productID)
	s.register(t, "one")
	s.register(t, "two")
	device := "/nodes/" + uintString(s.nodes["one"])
	payload := map[string]any{
		"device_code": "one", "license_key": s.licenseKey, "product_id": s.productID, "version_code": "1.0.0",
	}
	check := func(route string, want int, reason, message string, retry bool) {
		t.Helper()
		status, resp, err := doJSONRaw(s.router, http.MethodPost, "/access/"+route, payload)
		if err != nil || status != want || resp.Code != want || resp.Message != message || resp.Reason != reason || resp.Retryable == nil || *resp.Retryable != retry || resp.Data != nil {
			t.Fatalf("%s expected %d %q (%q), got %d %q (%q) err=%v", route, want, reason, message, status, resp.Reason, resp.Message, err)
		}
	}
	online := func() {
		t.Helper()
		resp := doJSON(t, s.router, http.MethodPost, "/access/heartbeat", payload)
		if resp.Retryable != nil || resp.Reason != "" || resp.Data.(map[string]any)["online"] != true {
			t.Fatal("unexpected success envelope")
		}
	}
	online()
	payload["device_code"] = "two"
	check("heartbeat", 409, "seat_limit_reached", "maximum concurrent exceeded", true)
	payload["device_code"] = "three"
	check("register", 409, "binding_limit_reached", "license has reached max nodes", false)
	payload["device_code"] = "one"
	payload["version_code"] = "not-a-version"
	check("heartbeat", 400, "version_unsupported", "product version not supported", false)
	payload["version_code"] = "1.0.0"
	doJSON(t, s.router, http.MethodPatch, product, map[string]any{"status": 2})
	check("heartbeat", 403, "product_disabled", "product disabled", false)
	doJSON(t, s.router, http.MethodPatch, product, map[string]any{"status": 1})
	doJSON(t, s.router, http.MethodPost, device+"/ban", map[string]any{"reason": "test"})
	check("heartbeat", 403, "node_banned", "invalid node", false)
	doJSON(t, s.router, http.MethodPost, device+"/unban", map[string]any{})
	online()
	doJSON(t, s.router, http.MethodPost, license+"/revoke", map[string]any{})
	check("heartbeat", 403, "license_revoked", "invalid license", false)
	check("register", 409, "license_revoked", "license not available", false)
	doJSON(t, s.router, http.MethodPost, license+"/restore", map[string]any{})
	doJSON(t, s.router, http.MethodPost, license+"/renew", map[string]any{"extra_hours": -25, "operation_id": "shorten"})
	check("heartbeat", 409, "license_expired", "license expired", false)
	check("register", 409, "license_expired", "license not available", false)
	doJSON(t, s.router, http.MethodPost, license+"/renew", map[string]any{"extra_hours": 24, "operation_id": "renew"})
	online()
	doJSON(t, s.router, http.MethodDelete, "/node-bindings", map[string]any{"node_id": s.nodes["one"], "license_id": s.licenseID})
	check("heartbeat", 409, "binding_unbound", "binding not bound", false)
	s.register(t, "one")
	online()
}

func TestAccessFailureRedactsInternalErrors(t *testing.T) {
	rec := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(rec)
	accessFailure(ctx, errors.New("private database details"))
	var got CommonResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != 500 || got.Message != "internal server error" || got.Reason != "service_unavailable" || got.Retryable == nil || !*got.Retryable {
		t.Fatalf("unexpected internal error envelope: %v %d %q", err, rec.Code, got.Reason)
	}
}

func TestAccessFailureSessionIdentity(t *testing.T) {
	s := newSimpleProductScenario(t, 1, 1)
	activateSession(t, s, "demo", "")
	payload := sessionBody(s, "demo")
	// The common test helper supplies an admin bearer. Never treat it as an access session.
	status, resp, err := doJSONRaw(s.router, http.MethodPost, "/access/heartbeat", payload)
	if err != nil || status != 403 || resp.Reason != "session_invalid" || resp.Retryable == nil || *resp.Retryable {
		t.Fatalf("invalid session should stop: %d %q %v", status, resp.Reason, err)
	}
	payload["request_session"], payload["license_key"] = true, s.licenseKey
	status, resp, err = doJSONRaw(s.router, http.MethodPost, "/access/register", payload)
	if err != nil || status != 409 || resp.Reason != "session_active" || resp.Retryable == nil || *resp.Retryable {
		t.Fatalf("session already active should stop: %d %q %v", status, resp.Reason, err)
	}
}
