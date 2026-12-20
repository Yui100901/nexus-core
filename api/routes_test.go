package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"nexus-core/global"
	"nexus-core/persistence/model"
)

func defaultRoutes(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	old := WebEngine
	t.Cleanup(func() { WebEngine = old })
	WebEngine = NewServer()
	RegisterDefaultRoutes()
	return WebEngine
}

func expectStatus(t *testing.T, router http.Handler, token, method, path string, payload any, want int) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("%s %s got %d, want %d", method, path, w.Code, want)
	}
}

func TestRegisterDefaultRoutes(t *testing.T) {
	scenario := newSimpleProductScenario(t, 1, 1)
	router := defaultRoutes(t)
	access := gin.H{"device_code": "route-node", "license_key": scenario.licenseKey, "product_id": scenario.productID, "version_code": "1.0.0"}
	doJSONWithToken(t, router, "", "GET", "/health", nil)
	reg := doJSONWithToken(t, router, "", "POST", "/access/register", access)
	nodeToken := reg.Data.(map[string]interface{})["node_token"].(string)
	doJSONWithToken(t, router, "", "POST", "/access/heartbeat", access)
	session := doJSON(t, router, "GET", "/admin/session", nil)
	if session.Data.(map[string]interface{})["control_enabled"] != true {
		t.Fatal("control unexpectedly disabled")
	}

	for _, route := range router.Routes() {
		key := route.Method + " " + route.Path
		switch key {
		case "GET /health", "POST /access/register", "POST /access/heartbeat", "GET /access/ws", "POST /access/secure":
			continue
		}
		parts := strings.Split(route.Path, "/")
		for i, part := range parts {
			if strings.HasPrefix(part, ":") {
				parts[i] = "1"
			}
			if strings.HasPrefix(part, "*") {
				parts[i] = "doc.json"
			}
		}
		path := strings.Join(parts, "/")
		expectStatus(t, router, "", route.Method, path, nil, 401)
		switch key {
		case "GET /node-control/ws", "POST /node-capabilities", "POST /control-commands/:id/complete":
			expectStatus(t, router, testAdminToken, route.Method, path, nil, 403)
		default:
			expectStatus(t, router, "wrong", route.Method, path, nil, 401)
			expectStatus(t, router, nodeToken, route.Method, path, nil, 403)
		}
	}
	// Well-formed writes with no valid authority must leave no audit or data changes.
	create := gin.H{"name": "should-not-exist"}
	expectStatus(t, router, "", "POST", "/products", create, 401)
	expectStatus(t, router, nodeToken, "POST", "/product/createProduct", create, 403)
	var count int64
	if err := global.DB.Model(&model.Product{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("products=%d, err=%v", count, err)
	}
	for _, p := range []string{"/products", "/licenses", "/nodes", "/monitor/online", "/audit-logs", "/control-services", "/product/getByID?id=1"} {
		doJSON(t, router, "GET", p, nil)
	}
	var logs []model.AuditLog
	if err := global.DB.Find(&logs).Error; err != nil {
		t.Fatal(err)
	}
	operators := map[string]bool{}
	for _, log := range logs {
		operators[log.Operator] = true
		if strings.Contains(string(log.Data), testAdminToken) || strings.Contains(string(log.Data), nodeToken) {
			t.Fatal("credential in audit data")
		}
	}
	if !operators["admin"] || !operators["client"] {
		t.Errorf("missing audit identity: %v", operators)
	}
}

func TestClosedByDefault(t *testing.T) {
	scenario := newSimpleProductScenario(t, 1, 1)
	t.Setenv("NEXUS_CONTROL_ENABLED", "")
	router := defaultRoutes(t)
	session := doJSON(t, router, "GET", "/admin/session", nil)
	if session.Data.(map[string]interface{})["control_enabled"] != false {
		t.Fatal("control enabled by default")
	}
	for _, path := range []string{"/control-commands", "/control-services", "/node-capabilities", "/control-commands/1/complete"} {
		expectStatus(t, router, testAdminToken, "POST", path, nil, 403)
	}
	expectStatus(t, router, testAdminToken, "GET", "/node-control/ws?node_id=1", nil, 403)
	t.Setenv("NEXUS_ADMIN_TOKEN", "")
	router = defaultRoutes(t)
	expectStatus(t, router, testAdminToken, "GET", "/admin/session", nil, 401)
	expectStatus(t, router, testAdminToken, "POST", "/products", gin.H{"name": "forbidden"}, 401)
	access := gin.H{"device_code": "license-only", "license_key": scenario.licenseKey, "product_id": scenario.productID, "version_code": "1.0.0"}
	reg := doJSONWithToken(t, router, "", "POST", "/access/register", access)
	if _, ok := reg.Data.(map[string]interface{})["node_token"]; ok {
		t.Fatal("unexpected control credential")
	}
	doJSONWithToken(t, router, "", "POST", "/access/heartbeat", access)
	t.Setenv("NEXUS_CONTROL_ENABLED", "true")
	upgraded := doJSONWithToken(t, router, "", "POST", "/access/register", access)
	if upgraded.Data.(map[string]interface{})["node_token"] == nil {
		t.Fatal("legacy binding failed to enroll")
	}
}
