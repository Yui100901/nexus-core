package api

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"nexus-core/domain/service"
	"nexus-core/global"
	"nexus-core/persistence/model"
)

func injectControlAuditFailure(t *testing.T, condition string) func() {
	t.Helper()
	if err := global.DB.Exec("CREATE TRIGGER reject_audit BEFORE INSERT ON audit_log WHEN " + condition + " BEGIN SELECT RAISE(ABORT, 'audit failure'); END").Error; err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := global.DB.Exec("DROP TRIGGER reject_audit").Error; err != nil {
			t.Fatal(err)
		}
	}
}

func dialControlNode(t *testing.T, server *httptest.Server, nodeID uint, token string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/node-control/ws?node_id="+uintString(nodeID), http.Header{"Authorization": []string{"Bearer " + token}})
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func TestControlAuditRollbackBeforeDispatch(t *testing.T) {
	ctx := setupControlAPITest(t)
	nodeID, _, token := seedControlAPITarget(t, ctx)
	router := defaultRoutes(t)
	def := gin.H{"identifier": "check_audit", "name": "Original", "service_type": "command"}
	restore := injectControlAuditFailure(t, "NEW.resource_type='control_service'")
	expectStatus(t, router, testAdminToken, "POST", "/control-services", def, 500)
	restore()
	created := doJSON(t, router, "POST", "/control-services", def)
	path := "/control-services/" + uintString(uint(created.Data.(map[string]any)["id"].(float64)))
	restore = injectControlAuditFailure(t, "NEW.resource_type='control_service'")
	expectStatus(t, router, testAdminToken, "PATCH", path, gin.H{"name": "Changed"}, 500)
	expectStatus(t, router, testAdminToken, "POST", path+"/status", gin.H{"status": 2}, 500)
	expectStatus(t, router, testAdminToken, "DELETE", path, nil, 500)
	restore()
	got := doJSON(t, router, "GET", path, nil).Data.(map[string]any)
	if got["name"] != "Original" || got["status"] != float64(1) {
		t.Fatalf("service changed: %v", got)
	}

	var deliveries atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { deliveries.Add(1) }))
	defer receiver.Close()
	publisher := &apiFakeMQTTPublisher{}
	old := service.DefaultMQTTPublisher
	service.DefaultMQTTPublisher = publisher
	defer func() { service.DefaultMQTTPublisher = old }()
	server := httptest.NewServer(router)
	defer server.Close()
	conn := dialControlNode(t, server, nodeID, token)
	defer conn.Close()
	cap := gin.H{"node_id": nodeID, "service_identifier": "check_audit", "protocol": "http", "endpoint": receiver.URL, "schema": gin.H{}}
	restore = injectControlAuditFailure(t, "NEW.resource_type='node_capability'")
	expectStatus(t, router, token, "POST", "/node-capabilities", cap, 500)
	restore()
	var count int64
	if err := global.DB.Model(&model.NodeServiceCapability{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("capabilities=%d err=%v", count, err)
	}
	doJSONWithToken(t, router, token, "POST", "/node-capabilities", cap)
	cap["endpoint"] = receiver.URL + "/new"
	restore = injectControlAuditFailure(t, "NEW.resource_type='node_capability'")
	expectStatus(t, router, token, "POST", "/node-capabilities", cap, 500)
	restore()
	var saved model.NodeServiceCapability
	if err := global.DB.First(&saved).Error; err != nil || saved.Endpoint == nil || *saved.Endpoint != receiver.URL {
		t.Fatalf("capability changed: %+v err=%v", saved, err)
	}

	restore = injectControlAuditFailure(t, "NEW.resource_type='control_command' AND NEW.action='dispatch'")
	for _, protocol := range []string{"http", "mqtt", "websocket"} {
		cap["protocol"] = protocol
		if protocol == "mqtt" {
			cap["endpoint"] = "nodes/audit"
		}
		if protocol == "websocket" {
			delete(cap, "endpoint")
		}
		doJSONWithToken(t, router, token, "POST", "/node-capabilities", cap)
		expectStatus(t, router, testAdminToken, "POST", "/control-commands", gin.H{"node_id": nodeID, "service_identifier": "check_audit", "payload": gin.H{}}, 500)
	}
	restore()
	if deliveries.Load() != 0 || publisher.topic != "" {
		t.Fatalf("unexpected dispatch: http=%d mqtt=%s", deliveries.Load(), publisher.topic)
	}
	if err := conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("websocket command delivered")
	} else if e, ok := err.(net.Error); !ok || !e.Timeout() {
		t.Fatal(err)
	}
	for _, table := range []string{"control_command", "control_command_log", "audit_log"} {
		q := global.DB.Table(table)
		if table == "audit_log" {
			q = q.Where("resource_type='control_command'")
		}
		if err := q.Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("unexpected %s rows=%d err=%v", table, count, err)
		}
	}
}

func TestControlReceiptRecoveryAndIdempotency(t *testing.T) {
	ctx := setupControlAPITest(t)
	nodeID, _, token := seedControlAPITarget(t, ctx)
	router := defaultRoutes(t)
	cfg := global.GetConfig()
	old := cfg.Control.DispatchMaxRetries
	cfg.Control.DispatchMaxRetries = 2
	defer func() { cfg.Control.DispatchMaxRetries = old }()
	var deliveries atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deliveries.Add(1)
		// Only one DB connection is available. This query must see committed intent.
		var audit model.AuditLog
		if err := global.DB.Where("resource_type='control_command' AND resource_id=? AND action='dispatch'", r.Header.Get("X-Nexus-Command-ID")).First(&audit).Error; err != nil || audit.Operator != "admin" {
			t.Errorf("missing dispatch audit before delivery: %v", err)
		}
		_ = json.NewEncoder(w).Encode(gin.H{"value": "sensitive-result"})
	}))
	defer receiver.Close()
	doJSON(t, router, "POST", "/control-services", gin.H{"identifier": "check_audit", "name": "Check", "service_type": "command"})
	doJSONWithToken(t, router, token, "POST", "/node-capabilities", gin.H{"node_id": nodeID, "service_identifier": "check_audit", "protocol": "http", "endpoint": receiver.URL + "/sensitive-endpoint", "schema": gin.H{}})
	restore := injectControlAuditFailure(t, "NEW.action='receipt'")
	status, response, err := doJSONRaw(router, "POST", "/control-commands", gin.H{"node_id": nodeID, "service_identifier": "check_audit", "payload": gin.H{"text": "sensitive-payload"}})
	if status != 202 || err != nil || deliveries.Load() != 1 {
		t.Fatalf("dispatch status=%d sends=%d err=%v", status, deliveries.Load(), err)
	}
	data := response.Data.(map[string]any)
	if data["receipt_pending"] != true || data["status"] != float64(service.ControlCommandStatusSent) {
		t.Fatal(data)
	}
	id := uint(data["id"].(float64))
	path := "/control-commands/" + uintString(id) + "/complete"
	receipt := gin.H{"command_id": id, "status": "success", "result": gin.H{"value": "sensitive-result"}}
	expectStatus(t, router, token, "POST", path, receipt, 500)
	var saved model.ControlCommand
	if err := global.DB.First(&saved, id).Error; err != nil || saved.CompletedAt != nil || saved.Status != service.ControlCommandStatusSent {
		t.Fatalf("receipt committed without audit: %+v %v", saved, err)
	}

	server := httptest.NewServer(router)
	defer server.Close()
	conn := dialControlNode(t, server, nodeID, token)
	if err := conn.WriteJSON(receipt); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err == nil || !websocket.IsCloseError(err, websocket.CloseAbnormalClosure) {
		t.Fatalf("expected disconnect after failed receipt, got %v", err)
	}
	_ = conn.Close()
	restore()
	conn = dialControlNode(t, server, nodeID, token)
	defer conn.Close()
	if err := conn.WriteJSON(receipt); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := global.DB.First(&saved, id).Error; err != nil {
			t.Fatal(err)
		}
		if saved.Status == service.ControlCommandStatusSuccess {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("receipt retry did not commit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	doJSONWithToken(t, router, token, "POST", path, receipt)
	expectStatus(t, router, token, "POST", path, gin.H{"status": "failed"}, 409)
	expectStatus(t, router, token, "POST", path, gin.H{"status": "success", "result": gin.H{"value": "changed"}}, 409)
	var audits []model.AuditLog
	if err := global.DB.Where("resource_type IN ?", []string{"control_service", "node_capability", "control_command"}).Find(&audits).Error; err != nil {
		t.Fatal(err)
	}
	receipts := 0
	for _, a := range audits {
		if strings.Contains(string(a.Data), "sensitive-") || strings.Contains(string(a.Data), token) {
			t.Fatalf("audit leaked user data %s", a.Data)
		}
		if a.Action == "receipt" {
			receipts++
			var fields map[string]any
			if err := json.Unmarshal(a.Data, &fields); err != nil || a.Operator != "node:"+uintString(nodeID) || a.ResourceID != id || a.CreatedAt.IsZero() || fields["service"] != "check_audit" || fields["node_id"] != float64(nodeID) || fields["command_id"] != float64(id) || fields["status"] != float64(service.ControlCommandStatusSuccess) {
				t.Fatalf("incomplete receipt audit: %+v", a)
			}
		}
	}
	var logs []model.ControlCommandLog
	if err := global.DB.Where("command_id=?", id).Order("id").Find(&logs).Error; err != nil {
		t.Fatal(err)
	}
	if receipts != 1 || len(logs) != 3 || logs[2].Event != "succeeded" || deliveries.Load() != 1 {
		t.Fatalf("receipts=%d events=%v sends=%d", receipts, logs, deliveries.Load())
	}
	for _, log := range logs {
		if log.Message != nil || string(log.Data) != "{}" {
			t.Fatal("execution log leaked data")
		}
	}
}

func TestUnbindDuringHTTPControlDispatch(t *testing.T) {
	s := newSimpleProductScenario(t, 1, 1)
	s.router = defaultRoutes(t)
	token := s.register(t, "http-node")["node_token"].(string)
	if code, _, err := s.heartbeatRaw("http-node"); code != 200 || err != nil {
		t.Fatalf("heartbeat: %d %v", code, err)
	}
	node := s.nodes["http-node"]
	createScopeService(t, s.router, "ping", 0)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Interleave unbind between dispatch and the synchronous receipt.
		status, _, err := doJSONRaw(s.router, "DELETE", "/node-bindings", gin.H{"node_id": node, "license_id": s.licenseID})
		if err != nil || status != 200 {
			t.Errorf("unbind: %d %v", status, err)
		}
		_ = json.NewEncoder(w).Encode(gin.H{"late": true})
	}))
	defer receiver.Close()
	doJSONWithToken(t, s.router, token, "POST", "/node-capabilities", gin.H{
		"node_id": node, "service_identifier": "ping", "protocol": "http", "endpoint": receiver.URL, "schema": gin.H{},
	})
	cmd := doJSON(t, s.router, "POST", "/control-commands", gin.H{
		"node_id": node, "service_identifier": "ping", "payload": gin.H{},
	}).Data.(map[string]any)
	if cmd["status"] != float64(service.ControlCommandStatusInvalidated) || cmd["receipt_pending"] == true || cmd["result"] != nil {
		t.Fatalf("late HTTP response overrode invalidation: %v", cmd)
	}
	newToken := s.register(t, "http-node")["node_token"].(string)
	path := "/control-commands/" + uintString(uint(cmd["id"].(float64)))
	for _, nodeToken := range []string{token, newToken} {
		expectStatus(t, s.router, nodeToken, "POST", path+"/complete", gin.H{"status": "success"}, 403)
	}
	rows := doJSON(t, s.router, "GET", "/control-commands?status=6", nil).Data.([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"] != cmd["id"] {
		t.Fatal("invalidated command missing from admin history")
	}
}
