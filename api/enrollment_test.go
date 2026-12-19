package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"

	"nexus-core/global"
	"nexus-core/persistence/model"
)

func TestEnrollmentAPI(t *testing.T) {
	s := newSimpleProductScenario(t, 2, 2)
	s.router = defaultRoutes(t)
	clean := func(want int) {
		t.Helper()
		resp := doJSON(t, s.router, http.MethodDelete, "/node-cleanups/unbound", nil)
		if n := int(resp.Data.(map[string]interface{})["deleted"].(float64)); n != want {
			t.Fatalf("cleanup reported %d, want %d", n, want)
		}
		var last model.AuditLog
		if err := global.DB.Where("action = ?", "clean_unbound").Last(&last).Error; err != nil {
			t.Fatal(err)
		}
		var data struct {
			Deleted *int `json:"deleted"`
		}
		if err := json.Unmarshal(last.Data, &data); err != nil || data.Deleted == nil || *data.Deleted != want {
			t.Fatalf("wrong cleanup audit %s", last.Data)
		}
	}
	clean(0)
	doJSON(t, s.router, http.MethodPost, "/nodes", gin.H{"device_code": "unused"})
	clean(1)
	clean(0)

	a := s.register(t, "a")
	oldID := s.nodes["a"]
	s.register(t, "b")
	if status, _, err := s.heartbeatRaw("a"); err != nil || status != 200 {
		t.Fatalf("initial heartbeat: %d %v", status, err)
	}
	for range 2 {
		doJSON(t, s.router, http.MethodDelete, "/licenses/"+uintString(s.licenseID)+"/bindings", nil)
		online := doJSON(t, s.router, http.MethodGet, "/monitor/online", nil)
		if online.Data.(map[string]interface{})["total_online"] != float64(0) {
			t.Fatal("clearing a license did not release its seats")
		}
	}
	rebound := s.register(t, "a")
	if s.nodes["a"] != oldID || rebound["current_node_count"] != float64(1) || rebound["node_token"] == a["node_token"] {
		t.Fatal("rebind should reuse only the existing node")
	}
	clean(1)
	expectStatus(t, s.router, testAdminToken, "GET", "/nodes/"+uintString(s.nodes["b"]), nil, 404)
	if status, _, err := s.heartbeatRaw("a"); err != nil || status != 200 {
		t.Fatalf("heartbeat after rebind: %d %v", status, err)
	}

	doJSON(t, s.router, "POST", "/control-services", gin.H{"identifier": "ping", "name": "Ping", "service_type": "command"})
	oldToken := rebound["node_token"].(string)
	report := gin.H{"node_id": oldID, "service_identifier": "ping", "protocol": "websocket", "schema": gin.H{}}
	doJSONWithToken(t, s.router, oldToken, "POST", "/node-capabilities", report)
	var binding model.NodeLicenseBinding
	if err := global.DB.Where("node_id = ?", oldID).First(&binding).Error; err != nil {
		t.Fatal(err)
	}
	pending := model.ControlCommand{NodeID: oldID, BindingID: binding.ID, ServiceIdentifier: "ping"}
	if err := global.DB.Create(&pending).Error; err != nil {
		t.Fatal(err)
	}
	doJSON(t, s.router, http.MethodDelete, "/nodes/"+uintString(oldID), nil)
	replacement := s.register(t, "a")
	if s.nodes["a"] == oldID || replacement["node_token"] == oldToken || replacement["current_node_count"] != float64(1) {
		t.Fatal("device code reused the deleted identity")
	}
	status, beat, err := s.heartbeatRaw("a")
	if err != nil || status != 200 || beat.Data.(map[string]interface{})["pending_control"].(map[string]interface{})["count"] != float64(0) {
		t.Fatal("new identity received an old command or missed its heartbeat")
	}
	report["node_id"] = s.nodes["a"]
	expectStatus(t, s.router, oldToken, "POST", "/node-capabilities", report, 403)
	expectStatus(t, s.router, testAdminToken, "POST", "/control-commands", gin.H{"node_id": s.nodes["a"], "service_identifier": "ping", "payload": gin.H{}}, 404)
	expectStatus(t, s.router, replacement["node_token"].(string), "POST", "/control-commands/"+uintString(pending.ID)+"/complete", gin.H{"status": "success"}, 403)
}
