package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"nexus-core/domain/entity"
	"nexus-core/domain/service"
	"nexus-core/global"
	"nexus-core/persistence/model"
)

func TestNodeCredentialOwnershipAndRotation(t *testing.T) {
	scenario := newSimpleProductScenario(t, 2, 2)
	router := defaultRoutes(t)
	scenario.router = router
	prev := service.DefaultMQTTPublisher
	publisher := &apiFakeMQTTPublisher{}
	service.DefaultMQTTPublisher = publisher
	t.Cleanup(func() { service.DefaultMQTTPublisher = prev })
	doJSON(t, router, "POST", "/control-services", gin.H{"identifier": "test_command", "name": "test", "service_type": "command"})
	tokenA := scenario.register(t, "device-a")["node_token"].(string)
	tokenB := scenario.register(t, "device-b")["node_token"].(string)
	a, b := scenario.nodes["device-a"], scenario.nodes["device-b"]
	if a == b || tokenA == tokenB {
		t.Fatal("expected independent identities")
	}
	for _, device := range []string{"device-a", "device-b"} {
		if code, _, err := scenario.heartbeatRaw(device); err != nil || code != 200 {
			t.Fatalf("heartbeat %s: %d %v", device, code, err)
		}
	}
	accessA := gin.H{"device_code": "device-a", "license_key": scenario.licenseKey, "product_id": scenario.productID, "version_code": "1.0.0"}
	for _, token := range []string{"", tokenB} {
		reg := doJSONWithToken(t, router, token, "POST", "/access/register", accessA)
		if _, ok := reg.Data.(map[string]interface{})["node_token"]; ok {
			t.Fatal("credential disclosed on duplicate registration")
		}
	}
	var binding model.NodeLicenseBinding
	if err := global.DB.Where("node_id = ?", a).First(&binding).Error; err != nil {
		t.Fatal(err)
	}
	if binding.ControlTokenHash == "" || binding.ControlTokenHash == tokenA {
		t.Fatal("expected only the node token digest at rest")
	}

	report := func(node uint, endpoint string) gin.H {
		return gin.H{"node_id": node, "service_identifier": "test_command", "schema": gin.H{}, "protocol": "mqtt", "endpoint": endpoint}
	}
	doJSONWithToken(t, router, tokenA, "POST", "/node-capabilities", report(a, "topic-a"))
	doJSONWithToken(t, router, tokenB, "POST", "/node-capabilities", report(b, "topic-b"))
	expectStatus(t, router, tokenB, "POST", "/node-capabilities", report(a, "wrong"), 403)
	expectStatus(t, router, tokenA, "POST", "/node-capabilities", report(b, "wrong"), 403)
	send := func(node uint) gin.H {
		return gin.H{"node_id": node, "service_identifier": "test_command", "payload": gin.H{}}
	}
	create := func(node uint, topic string) uint {
		t.Helper()
		cmd := doJSON(t, router, "POST", "/control-commands", send(node))
		if publisher.topic != topic {
			t.Fatal("endpoint changed by another node")
		}
		return uint(cmd.Data.(map[string]interface{})["id"].(float64))
	}
	idA, idB := create(a, "topic-a"), create(b, "topic-b")
	completeA := "/control-commands/" + uintString(idA) + "/complete"
	expectStatus(t, router, tokenB, "POST", completeA, gin.H{"status": "success"}, 403)
	expectStatus(t, router, testAdminToken, "POST", completeA, gin.H{"status": "success"}, 403)

	server := httptest.NewServer(router)
	defer server.Close()
	dial := func(node uint, token string, status int) *websocket.Conn {
		t.Helper()
		url := "ws" + strings.TrimPrefix(server.URL, "http") + "/node-control/ws?node_id=" + uintString(node)
		conn, resp, err := websocket.DefaultDialer.Dial(url, http.Header{"Authorization": []string{"Bearer " + token}})
		if resp == nil || resp.StatusCode != status || (status == 101 && err != nil) {
			t.Fatalf("websocket handshake should return %d: %v", status, err)
		}
		if status != 101 {
			resp.Body.Close()
		}
		return conn
	}
	connA := dial(a, tokenA, 101)
	defer connA.Close()
	dial(a, tokenB, 403)
	// An unsolicited receipt must pass the same ownership checks as a pending
	// response. The owner's receipt also proves the rejected dial did not evict A.
	for _, id := range []uint{idB, idA} {
		if err := connA.WriteJSON(service.ControlCommandResponse{CommandID: id, Status: "success"}); err != nil {
			t.Fatal(err)
		}
	}
	status := func(id uint) int {
		t.Helper()
		var cmd model.ControlCommand
		if err := global.DB.First(&cmd, id).Error; err != nil {
			t.Fatal(err)
		}
		return cmd.Status
	}
	deadline := time.Now().Add(3 * time.Second)
	for status(idA) != service.ControlCommandStatusSuccess {
		if time.Now().After(deadline) {
			t.Fatal("receipt from owner was not stored")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status(idB) != service.ControlCommandStatusSent {
		t.Fatal("foreign receipt changed command")
	}
	doJSONWithToken(t, router, tokenB, "POST", "/control-commands/"+uintString(idB)+"/complete", gin.H{"status": "success"})
	expectStatus(t, router, tokenA, "POST", completeA, gin.H{"status": "failed"}, 409)

	wsReport := gin.H{"node_id": a, "service_identifier": "test_command", "protocol": "websocket", "schema": gin.H{}}
	doJSONWithToken(t, router, tokenA, "POST", "/node-capabilities", wsReport)
	rotated := doJSONWithToken(t, router, tokenA, "POST", "/access/register", accessA).Data.(map[string]interface{})["node_token"].(string)
	if rotated == tokenA {
		t.Fatal("rotation returned old credential")
	}
	dial(a, tokenA, 403)
	expectStatus(t, router, tokenA, "POST", "/node-capabilities", wsReport, 403)
	failed := doJSON(t, router, "POST", "/control-commands", send(a)).Data.(map[string]interface{})
	if int(failed["status"].(float64)) != service.ControlCommandStatusFailed {
		t.Fatal("dispatch accepted a stale connection")
	}
	reconnected := dial(a, rotated, 101)
	defer reconnected.Close()
	if err := global.DB.Model(&model.Node{}).Where("id = ?", a).Update("status", entity.NodeStatusBanned).Error; err != nil {
		t.Fatal(err)
	}
	expectStatus(t, router, testAdminToken, "POST", "/control-commands", send(a), 403)
	dial(a, rotated, 403)
	if err := global.DB.Model(&model.Node{}).Where("id = ?", a).Update("status", entity.NodeStatusNormal).Error; err != nil {
		t.Fatal(err)
	}
	doJSON(t, router, "DELETE", "/node-bindings", gin.H{"node_id": a, "license_id": scenario.licenseID})
	dial(a, rotated, 403)
	expectStatus(t, router, testAdminToken, "POST", "/control-commands", send(a), 403)
	replacement := doJSONWithToken(t, router, "", "POST", "/access/register", accessA).Data.(map[string]interface{})["node_token"].(string)
	if replacement == rotated {
		t.Fatal("rebound device retained old credential")
	}
	dial(a, rotated, 403)
	expectStatus(t, router, testAdminToken, "POST", "/control-commands", send(a), 404)
	doJSONWithToken(t, router, replacement, "POST", "/node-capabilities", wsReport)
}
