package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"nexus-core/domain/service"
	"nexus-core/global"
	"nexus-core/persistence/base"
	"nexus-core/persistence/model"
)

func scopeSelection(mode string, names ...string) gin.H {
	return gin.H{"mode": mode, "service_identifiers": append([]string{}, names...)}
}

func readScope(t *testing.T, router http.Handler, path, mode string, allowed ...string) service.LicenseServiceScopeData {
	t.Helper()
	got := doJSON(t, router, "GET", path, nil)
	data, err := json.Marshal(got.Data)
	if err != nil {
		t.Fatal(err)
	}
	var scope service.LicenseServiceScopeData
	if err = json.Unmarshal(data, &scope); err != nil {
		t.Fatal(err)
	}
	var effective []string
	for _, item := range scope.Services {
		if item.Allowed {
			effective = append(effective, item.Identifier)
		}
	}
	if scope.Mode != mode || !slices.Equal(effective, allowed) {
		t.Fatalf("wanted %s allowing %v, got %+v", mode, allowed, scope)
	}
	return scope
}

func createScopeService(t *testing.T, r http.Handler, identifier string, productID uint) string {
	t.Helper()
	payload := gin.H{"identifier": identifier, "name": identifier, "service_type": "command"}
	if productID != 0 {
		payload["product_id"] = productID
	}
	created := doJSON(t, r, "POST", "/control-services", payload)
	return "/control-services/" + uintString(uint(created.Data.(map[string]any)["id"].(float64)))
}

func TestLicenseServiceScopeAdminFlow(t *testing.T) {
	first := newSimpleProductScenario(t, 1, 1)
	router := defaultRoutes(t)
	first.router = router
	other := doJSON(t, router, "POST", "/licenses", gin.H{"product_id": first.productID, "validity_hours": 24, "max_nodes": 1}).Data.(map[string]any)
	second := &simpleProductScenario{router: router, productID: first.productID, licenseID: uint(other["id"].(float64)), licenseKey: other["license_key"].(string), nodes: map[string]uint{}}
	a := first.register(t, "node-a")["node_token"].(string)
	b := second.register(t, "node-b")["node_token"].(string)
	nodeA, nodeB := first.nodes["node-a"], second.nodes["node-b"]
	for name, scenario := range map[string]*simpleProductScenario{"node-a": first, "node-b": second} {
		if code, _, err := scenario.heartbeatRaw(name); code != 200 || err != nil {
			t.Fatalf("heartbeat %s: %d %v", name, code, err)
		}
	}
	createScopeService(t, router, "common", 0)
	productPath := createScopeService(t, router, "specific", first.productID)
	pathA := "/licenses/" + uintString(first.licenseID) + "/service-scope"
	pathB := "/licenses/" + uintString(second.licenseID) + "/service-scope"
	initial := readScope(t, router, pathA, "all", "common", "specific")
	if !initial.Legacy || initial.LicenseID != first.licenseID || initial.ProductID != first.productID {
		t.Fatal(initial)
	}
	mock := &apiFakeMQTTPublisher{}
	previous := service.DefaultMQTTPublisher
	service.DefaultMQTTPublisher = mock
	defer func() { service.DefaultMQTTPublisher = previous }()
	capability := func(node uint, name string) gin.H {
		return gin.H{"node_id": node, "service_identifier": name, "protocol": "mqtt", "endpoint": "topic/" + uintString(node) + "/" + name, "schema": gin.H{}}
	}
	command := func(node uint, name string) gin.H {
		return gin.H{"node_id": node, "service_identifier": name, "payload": gin.H{}}
	}
	dispatch := func(node uint, name string) uint {
		t.Helper()
		mock.topic = ""
		data := doJSON(t, router, "POST", "/control-commands", command(node, name)).Data.(map[string]any)
		if mock.topic != capability(node, name)["endpoint"] {
			t.Fatal("unexpected command destination")
		}
		return uint(data["id"].(float64))
	}
	for _, name := range []string{"common", "specific"} {
		doJSONWithToken(t, router, a, "POST", "/node-capabilities", capability(nodeA, name))
		doJSONWithToken(t, router, b, "POST", "/node-capabilities", capability(nodeB, name))
	}
	denied := dispatch(nodeA, "specific")
	accepted := dispatch(nodeA, "common")
	server := httptest.NewServer(router)
	defer server.Close()
	conn := dialControlNode(t, server, nodeA, a)
	defer conn.Close()
	doJSON(t, router, "PUT", pathA, scopeSelection("allowlist", "common"))
	doJSON(t, router, "PUT", pathB, scopeSelection("allowlist", "specific"))
	doJSON(t, router, "PATCH", "/licenses/"+uintString(first.licenseID), gin.H{"feature_mask": "specific"})
	readScope(t, router, pathA, "allowlist", "common")
	readScope(t, router, pathB, "allowlist", "specific")
	mock.topic = ""
	for _, tc := range []struct {
		node        uint
		token, name string
	}{{nodeA, a, "specific"}, {nodeB, b, "common"}} {
		expectStatus(t, router, tc.token, "POST", "/node-capabilities", capability(tc.node, tc.name), 403)
		expectStatus(t, router, testAdminToken, "POST", "/control-commands", command(tc.node, tc.name), 403)
	}
	if mock.topic != "" {
		t.Fatal("restricted dispatch reached MQTT")
	}
	complete := func(id uint) string { return "/control-commands/" + uintString(id) + "/complete" }
	expectStatus(t, router, a, "POST", complete(denied), gin.H{"status": "success"}, 403)
	// Send two receipts through the connection established before the change.
	// Waiting for the second proves the first was processed with the new scope.
	for _, id := range []uint{denied, accepted} {
		if err := conn.WriteJSON(gin.H{"command_id": id, "status": "success"}); err != nil {
			t.Fatal(err)
		}
	}
	status := func(id uint) int {
		return int(doJSON(t, router, "GET", "/control-commands/"+uintString(id), nil).Data.(map[string]any)["status"].(float64))
	}
	deadline := time.Now().Add(2 * time.Second)
	for status(accepted) != service.ControlCommandStatusSuccess {
		if time.Now().After(deadline) {
			t.Fatal("allowed receipt was not processed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status(denied) != service.ControlCommandStatusSent {
		t.Fatal("stale websocket authorized restricted receipt")
	}
	doJSONWithToken(t, router, a, "POST", "/node-capabilities", gin.H{"node_id": nodeA, "service_identifier": "common", "protocol": "websocket", "schema": gin.H{}})
	doJSON(t, router, "PUT", pathA, scopeSelection("allowlist"))
	if readScope(t, router, pathA, "none").Legacy {
		t.Fatal("empty explicit scope became legacy")
	}
	expectStatus(t, router, testAdminToken, "POST", "/control-commands", command(nodeA, "common"), 403)
	expectStatus(t, router, a, "GET", "/node-control/ws?node_id="+uintString(nodeA), nil, 403)
	doJSON(t, router, "PUT", pathA, scopeSelection("all"))
	readScope(t, router, pathA, "all", "common", "specific")
	doJSONWithToken(t, router, a, "POST", complete(denied), gin.H{"status": "success"})
	bID := dispatch(nodeB, "specific")
	doJSON(t, router, "POST", productPath+"/status", gin.H{"status": 2})
	readScope(t, router, pathB, "allowlist")
	readScope(t, router, pathA, "all", "common")
	expectStatus(t, router, b, "POST", complete(bID), gin.H{"status": "success"}, 404)
	expectStatus(t, router, b, "POST", "/node-capabilities", capability(nodeB, "specific"), 404)
	expectStatus(t, router, testAdminToken, "POST", "/control-commands", command(nodeB, "specific"), 404)
	expectStatus(t, router, testAdminToken, "PUT", pathB, scopeSelection("allowlist", "specific"), 403)
	doJSON(t, router, "POST", productPath+"/status", gin.H{"status": 1})
	doJSONWithToken(t, router, b, "POST", complete(bID), gin.H{"status": "success"})
	readScope(t, router, pathB, "allowlist", "specific")
	doJSON(t, router, "POST", "/licenses/"+uintString(second.licenseID)+"/revoke", nil)
	expectStatus(t, router, testAdminToken, "POST", "/control-commands", command(nodeB, "specific"), 403)
}

func TestLicenseServiceScopeValidationAndRollback(t *testing.T) {
	scenario := newSimpleProductScenario(t, 1, 1)
	router := defaultRoutes(t)
	token := scenario.register(t, "node")["node_token"].(string)
	path := "/licenses/" + uintString(scenario.licenseID) + "/service-scope"
	other := doJSON(t, router, "POST", "/products", gin.H{"name": "Other"}).Data.(map[string]any)
	createScopeService(t, router, "foreign", uint(other["id"].(float64)))
	createScopeService(t, router, "common", 0)
	unused := createScopeService(t, router, "unused", scenario.productID)
	if len(readScope(t, router, path, "all", "common", "unused").Services) != 2 {
		t.Fatal("foreign service listed")
	}
	for _, method := range []string{"GET", "PUT"} {
		expectStatus(t, router, "", method, path, scopeSelection("none"), 401)
		expectStatus(t, router, token, method, path, scopeSelection("none"), 403)
		expectStatus(t, router, testAdminToken, method, "/licenses/0/service-scope", scopeSelection("none"), 400)
		expectStatus(t, router, testAdminToken, method, "/licenses/9999/service-scope", scopeSelection("none"), 404)
	}
	for _, invalid := range []gin.H{{}, {"mode": "allowlist"}, {"mode": "all", "product_id": 4}, scopeSelection("invalid"), scopeSelection("none", "common"), scopeSelection("all", "common"), scopeSelection("allowlist", "common", "common"), scopeSelection("allowlist", " ")} {
		expectStatus(t, router, testAdminToken, "PUT", path, invalid, 400)
	}
	doJSON(t, router, "PUT", path, scopeSelection("allowlist", "unused"))
	expectStatus(t, router, testAdminToken, "PUT", path, scopeSelection("allowlist", "common", "foreign"), 403)
	restore := injectControlAuditFailure(t, "NEW.action='service_scope_update'")
	expectStatus(t, router, testAdminToken, "PUT", path, scopeSelection("none"), 500)
	restore()
	readScope(t, router, path, "allowlist", "unused")
	logs := doJSON(t, router, "GET", "/audit-logs?resource_type=license&resource_id="+uintString(scenario.licenseID)+"&action=service_scope_update", nil).Data.([]any)
	if len(logs) != 1 {
		t.Fatal(logs)
	}
	log := logs[0].(map[string]any)
	summary := log["data"].(map[string]any)
	if log["operator"] != "admin" || summary["license_id"] != float64(scenario.licenseID) || summary["before"].(map[string]any)["mode"] != "all" || summary["after"].(map[string]any)["service_identifiers"].([]any)[0] != "unused" {
		t.Fatalf("audit mismatch %v", log)
	}
	doJSON(t, router, "DELETE", unused, nil)
	readScope(t, router, path, "allowlist")
	expectStatus(t, router, testAdminToken, "PUT", path, scopeSelection("allowlist", "unused"), 403)
	expectStatus(t, router, token, "POST", "/node-capabilities", gin.H{"node_id": scenario.nodes["node"], "service_identifier": "common", "protocol": "websocket", "schema": gin.H{}}, 403)
	doJSON(t, router, "PUT", path, scopeSelection("none"))
	readScope(t, router, path, "none")
	t.Setenv("NEXUS_CONTROL_ENABLED", "")
	expectStatus(t, router, testAdminToken, "GET", path, nil, 403)
	expectStatus(t, router, testAdminToken, "PUT", path, scopeSelection("all"), 403)
}

// Simulate a legacy installation. All business edits in the tests above use the API.
func TestLegacyDisabledScopeDoesNotGrantAll(t *testing.T) {
	scenario := newSimpleProductScenario(t, 1, 1)
	router := defaultRoutes(t)
	token := scenario.register(t, "node")["node_token"].(string)
	path := "/licenses/" + uintString(scenario.licenseID) + "/service-scope"
	createScopeService(t, router, "common", 0)
	if err := global.DB.Create(&model.LicenseServiceScope{LicenseID: scenario.licenseID, ServiceIdentifier: "common", Status: 2}).Error; err != nil {
		t.Fatal(err)
	}
	// Reproduce startup against the previous schema, without a mode column.
	if err := global.DB.Exec("ALTER TABLE license DROP COLUMN service_scope_mode").Error; err != nil {
		t.Fatal(err)
	}
	base.AutoMigrate(global.DB)
	if !readScope(t, router, path, "allowlist").Legacy {
		t.Fatal("legacy mode not detected")
	}
	cap := gin.H{"node_id": scenario.nodes["node"], "service_identifier": "common", "protocol": "websocket", "schema": gin.H{}}
	expectStatus(t, router, token, "POST", "/node-capabilities", cap, 403)
	doJSON(t, router, "PUT", path, scopeSelection("allowlist", "common"))
	doJSONWithToken(t, router, token, "POST", "/node-capabilities", cap)
	readScope(t, router, path, "allowlist", "common")
}

func TestHTTPDeviceResultRechecksServiceScope(t *testing.T) {
	scenario := newSimpleProductScenario(t, 1, 1)
	router := defaultRoutes(t)
	token := scenario.register(t, "http-node")["node_token"].(string)
	if code, _, err := scenario.heartbeatRaw("http-node"); err != nil || code != 200 {
		t.Fatalf("heartbeat: %d %v", code, err)
	}
	nodeID := scenario.nodes["http-node"]
	createScopeService(t, router, "common", 0)
	path := "/licenses/" + uintString(scenario.licenseID) + "/service-scope"
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Revoke the service after dispatch but before the direct HTTP result.
		code, _, err := doJSONRaw(router, "PUT", path, scopeSelection("none"))
		if code != 200 || err != nil {
			t.Errorf("change scope in flight: %d %v", code, err)
		}
		_ = json.NewEncoder(w).Encode(gin.H{"done": true})
	}))
	defer receiver.Close()
	doJSONWithToken(t, router, token, "POST", "/node-capabilities", gin.H{"node_id": nodeID, "service_identifier": "common", "protocol": "http", "endpoint": receiver.URL, "schema": gin.H{}})
	code, response, err := doJSONRaw(router, "POST", "/control-commands", gin.H{"node_id": nodeID, "service_identifier": "common", "payload": gin.H{}})
	if code != 202 || err != nil {
		t.Fatalf("dispatch: %d %v", code, err)
	}
	id := uint(response.Data.(map[string]any)["id"].(float64))
	command := "/control-commands/" + uintString(id)
	saved := doJSON(t, router, "GET", command, nil).Data.(map[string]any)
	if saved["status"] != float64(service.ControlCommandStatusSent) {
		t.Fatal("HTTP receipt bypassed revoked scope")
	}
	expectStatus(t, router, token, "POST", command+"/complete", gin.H{"status": "success"}, 403)
}

func TestServiceScopePreservesSessionAndInvalidatesArchivePreview(t *testing.T) {
	s := newSimpleProductScenario(t, 1, 1)
	s.router = defaultRoutes(t)
	issued := doJSON(t, s.router, "POST", "/licenses", gin.H{
		"product_id": s.productID, "validity_hours": 24, "feature_mask": "client.pro",
	}).Data.(map[string]any)
	s.licenseID, s.licenseKey = uint(issued["id"].(float64)), issued["license_key"].(string)
	token := activateSession(t, s, "scoped", "")
	path := "/licenses/" + uintString(s.licenseID) + "/service-scope"
	doJSON(t, s.router, "PUT", path, scopeSelection("none"))
	beat := doJSONWithToken(t, s.router, token, "POST", sessionBeatPath, sessionBody(s, "scoped")).Data.(map[string]any)
	if beat["feature_mask"] != "client.pro" || beat["online"] != true {
		t.Fatal("control restriction changed client entitlement or device access")
	}

	createScopeService(t, s.router, "sync", s.productID)
	past := time.Now().Add(-time.Hour)
	if err := global.DB.Model(&model.License{}).Where("id = ?", s.licenseID).
		UpdateColumns(map[string]any{"expired_at": past, "updated_at": past}).Error; err != nil {
		t.Fatal(err)
	}
	preview := func() gin.H {
		data := doJSON(t, s.router, "POST", "/license-cleanups/preview", gin.H{"product_id": s.productID, "cutoff": time.Now()}).Data.(map[string]any)
		return gin.H{"preview_id": data["preview_id"], "confirm": true}
	}
	stale := preview()
	doJSON(t, s.router, "PUT", path, scopeSelection("allowlist", "sync"))
	if doJSON(t, s.router, "DELETE", "/license-cleanups/invalid", stale).Data.(map[string]any)["skipped"] != float64(1) {
		t.Fatal("changed license was archived from a stale preview")
	}
	readScope(t, s.router, path, "allowlist", "sync")
	doJSON(t, s.router, "DELETE", "/license-cleanups/invalid", preview())
	expectStatus(t, s.router, testAdminToken, "GET", path, nil, 404)
	expectStatus(t, s.router, testAdminToken, "PUT", path, scopeSelection("all"), 404)
	expectStatus(t, s.router, token, "POST", sessionBeatPath, sessionBody(s, "scoped"), 403)
	var count int64
	if err := global.DB.Model(&model.LicenseServiceScope{}).Where("license_id = ?", s.licenseID).Count(&count).Error; err != nil || count != 0 {
		t.Fatal("archived license retained an active control service scope")
	}
}
