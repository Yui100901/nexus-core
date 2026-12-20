package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func accessWSURL(t *testing.T, router http.Handler) string {
	t.Helper()
	// httptest.Server.Close does not wait for hijacked connections. Drain
	// handlers before the scenario tears down its database and global state.
	var handlers sync.WaitGroup
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		router.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		server.Close()
		handlers.Wait()
	})
	return "ws" + strings.TrimPrefix(server.URL, "http") + "/access/ws"
}

func dialAccessWS(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	origin := "http" + strings.TrimSuffix(strings.TrimPrefix(url, "ws"), "/access/ws")
	conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Origin": {origin}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.UnderlyingConn().SetDeadline(time.Now().Add(10 * time.Second))
	return conn
}

type accessTestReply struct {
	RequestID  string `json:"request_id"`
	Op         string `json:"op"`
	Code       int    `json:"code"`
	Message    string `json:"message"`
	Data       gin.H  `json:"data"`
	Reason     string `json:"reason"`
	Retryable  *bool  `json:"retryable"`
	RetryAfter int    `json:"retry_after"`
}

func callAccessWS(t *testing.T, conn *websocket.Conn, id, op, token string, data gin.H, code int, reason string) gin.H {
	t.Helper()
	req := gin.H{"request_id": id, "op": op, "data": data}
	if token != "" {
		req["token"] = token
	}
	if err := conn.WriteJSON(req); err != nil {
		t.Fatal(err)
	}
	var got accessTestReply
	if err := conn.ReadJSON(&got); err != nil {
		t.Fatal(err)
	}
	return got.check(t, id, op, code, reason)
}

func (got accessTestReply) check(t *testing.T, id, op string, code int, reason string) gin.H {
	t.Helper()
	if got.RequestID != id || got.Op != op || got.Code != code || got.Reason != reason || got.Message == "" {
		t.Fatalf("%s %s expected %d %q, got %s %s %d %q", id, op, code, reason, got.RequestID, got.Op, got.Code, got.Reason)
	}
	if code == 200 {
		if got.Retryable != nil || got.Data == nil || got.Data["license_key"] != nil || (op == "heartbeat" && (got.Data["online"] != true || got.Data["session_token"] != nil)) {
			t.Fatal("unexpected access success data")
		}
	} else {
		retry := reason == "seat_limit_reached" || reason == "service_overloaded"
		if got.Data != nil || got.Retryable == nil || *got.Retryable != retry || (code == 503 && got.RetryAfter != 1) {
			t.Fatalf("unexpected failure or retry policy for %s", id)
		}
	}
	return got.Data
}

func TestAccessWebSocketLifecycle(t *testing.T) {
	s := newSimpleProductScenario(t, 2, 1)
	t.Setenv("NEXUS_CONTROL_ENABLED", "false")
	url := accessWSURL(t, s.router)
	ws := dialAccessWS(t, url)
	a, b := sessionBody(s, "a"), sessionBody(s, "b")
	a["license_key"], b["license_key"] = s.licenseKey, s.licenseKey
	license := "/licenses/" + uintString(s.licenseID)
	first := callAccessWS(t, ws, "a1", "activate", "", a, 200, "")
	again := callAccessWS(t, ws, "a2", "register", "", a, 200, "")
	if first["binding_established"] != true || first["license_status"] != float64(1) || first["node_token"] != nil ||
		again["binding_established"] != false || again["current_node_count"] != float64(1) || first["node_id"] != again["node_id"] ||
		first["expired_at"] == nil || first["expired_at"] != again["expired_at"] {
		t.Fatal("activation did not create a single stable binding")
	}
	callAccessWS(t, ws, "b1", "register", "", b, 200, "")
	if err := ws.WriteMessage(websocket.PingMessage, nil); err != nil {
		t.Fatal(err)
	}
	// A subsequent response ensures that the server has processed the ping.
	callAccessWS(t, ws, "b2", "activate", "", b, 200, "")
	if doJSON(t, s.router, "GET", "/monitor/online", nil).Data.(map[string]any)["total_online"] != float64(0) {
		t.Fatal("registration or a transport ping occupied a seat")
	}
	beat := callAccessWS(t, ws, "a3", "heartbeat", "", a, 200, "")
	if beat["expired_at"] != first["expired_at"] || beat["feature_mask"] != first["feature_mask"] || beat["entitlement_version"] != first["entitlement_version"] {
		t.Fatal("heartbeat returned the wrong entitlement")
	}
	callAccessWS(t, ws, "b3", "heartbeat", "", b, 409, "seat_limit_reached")
	expectStatus(t, s.router, "", "POST", sessionBeatPath, b, 409)
	_ = ws.Close()
	ws = dialAccessWS(t, url)
	callAccessWS(t, ws, "b4", "heartbeat", "", b, 409, "seat_limit_reached")
	doJSON(t, s.router, "POST", license+"/renew", gin.H{"extra_hours": 12})
	renewed := callAccessWS(t, ws, "a4", "heartbeat", "", a, 200, "")
	if renewed["expired_at"] == beat["expired_at"] || renewed["entitlement_version"].(float64) <= beat["entitlement_version"].(float64) {
		t.Fatal("renewal not visible on the open socket")
	}
	doJSON(t, s.router, "POST", license+"/force-offline", nil)
	callAccessWS(t, ws, "a5", "heartbeat", "", a, 403, "license_forced_offline")
	callAccessWS(t, ws, "b5", "activate", "", b, 200, "")
	callAccessWS(t, ws, "b6", "heartbeat", "", b, 200, "")
	doJSON(t, s.router, "POST", license+"/revoke", nil)
	callAccessWS(t, ws, "b7", "heartbeat", "", b, 403, "license_revoked")
	callAccessWS(t, ws, "b8", "activate", "", b, 409, "license_revoked")
}

func TestAccessWebSocketSessionRotation(t *testing.T) {
	s := newSimpleProductScenario(t, 2, 1)
	ws := dialAccessWS(t, accessWSURL(t, s.router))
	register := sessionBody(s, "device")
	register["license_key"], register["request_session"] = s.licenseKey, true
	beat := sessionBody(s, "device")
	first := callAccessWS(t, ws, "1", "register", "", register, 200, "")
	token, node := first["session_token"].(string), first["node_token"].(string)
	key := sessionBody(s, "device")
	key["license_key"] = s.licenseKey
	if callAccessWS(t, ws, "repeat", "register", "", key, 200, "")["node_token"] != nil {
		t.Fatal("repeated registration disclosed a control credential")
	}
	if rotated := callAccessWS(t, ws, "control", "activate", node, key, 200, "")["node_token"].(string); rotated == "" || rotated == node {
		t.Fatal("failed to rotate the node credential")
	}
	expectStatus(t, s.router, token, "POST", sessionBeatPath, beat, 200)
	callAccessWS(t, ws, "2", "activate", "", register, 409, "session_active")
	next := activateSession(t, s, "device", token)
	callAccessWS(t, ws, "3", "heartbeat", token, beat, 403, "session_invalid")
	callAccessWS(t, ws, "4", "heartbeat", next, beat, 200, "")
	callAccessWS(t, ws, "5", "heartbeat", next, sessionBody(s, "other"), 403, "session_invalid")
	callAccessWS(t, ws, "6", "heartbeat", "", beat, 400, "bad_request")
	rotated := callAccessWS(t, ws, "7", "activate", next, register, 200, "")
	expectStatus(t, s.router, next, "POST", sessionBeatPath, beat, 403)
	token = rotated["session_token"].(string)
	callAccessWS(t, ws, "8", "heartbeat", token, key, 400, "bad_request")
	doJSON(t, s.router, "POST", "/nodes/"+uintString(s.nodes["device"])+"/ban", gin.H{})
	callAccessWS(t, ws, "9", "heartbeat", "", key, 403, "node_banned")
	callAccessWS(t, ws, "10", "activate", "", register, 403, "node_banned")
}

func TestAccessWebSocketBoundaries(t *testing.T) {
	t.Setenv("NEXUS_ACCESS_CONCURRENCY", "1")
	t.Setenv("NEXUS_ACCESS_QUEUE_SIZE", "0")
	s := newSimpleProductScenario(t, 1, 1)
	router := NewServer()
	ctrl := NewAccessController()
	ctrl.RegisterRoutes(router)
	url := accessWSURL(t, router)
	expectStatus(t, router, "", "GET", "/access/ws", nil, 400)
	for _, tc := range []struct {
		query   string
		headers http.Header
		want    int
	}{{"?token=secret", nil, 400}, {"", http.Header{"Origin": {"https://other.invalid"}}, 403}} {
		conn, resp, err := websocket.DefaultDialer.Dial(url+tc.query, tc.headers)
		if conn != nil {
			_ = conn.Close()
		}
		if err == nil || resp == nil || resp.StatusCode != tc.want {
			t.Fatalf("expected upgrade rejection %d", tc.want)
		}
		_ = resp.Body.Close()
	}
	for _, tc := range []struct {
		kind, size, want int
	}{{websocket.BinaryMessage, 1, websocket.CloseUnsupportedData}, {websocket.TextMessage, 16<<10 + 1, websocket.CloseMessageTooBig}} {
		ws := dialAccessWS(t, url)
		if err := ws.WriteMessage(tc.kind, make([]byte, tc.size)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ws.ReadMessage(); !websocket.IsCloseError(err, tc.want) {
			t.Fatalf("expected close %d, got %v", tc.want, err)
		}
	}

	ws := dialAccessWS(t, url)
	const fields = `"device_code":"n","product_id":1,"version_code":"1","license_key":"example"`
	const frame = `{"request_id":"ok","op":"register","data":{` + fields + `}}`
	for _, raw := range []string{
		`{`, frame + `{}`, strings.Replace(frame, "ok", "bad/id", 1), strings.Replace(frame, "ok", strings.Repeat("x", 65), 1),
		strings.Replace(frame, "register", "force-offline", 1),
		`{"request_id":"ok","op":"register","data":{}}`,
		`{"request_id":"ok","op":"register","admin":true,"data":{` + fields + `}}`,
		`{"request_id":"ok","op":"register","data":{` + fields + `,"admin":true}}`,
	} {
		if err := ws.WriteMessage(websocket.TextMessage, []byte(raw)); err != nil {
			t.Fatal(err)
		}
		var got accessTestReply
		if err := ws.ReadJSON(&got); err != nil || got.Code != 400 || got.Reason != "bad_request" || got.Retryable == nil || *got.Retryable || got.Data != nil {
			t.Fatalf("unexpected malformed frame response %d %q: %v", got.Code, got.Reason, err)
		}
	}
	data := sessionBody(s, "queue")
	data["license_key"] = s.licenseKey
	if !ctrl.gate.acquire(context.Background()) {
		t.Fatal("could not fill queue")
	}
	expectStatus(t, router, "", "POST", "/access/register", data, 503)
	for _, op := range []string{"register", "activate", "heartbeat"} {
		callAccessWS(t, ws, op, op, "", data, 503, "service_overloaded")
	}
	<-ctrl.gate.active
	callAccessWS(t, ws, "recovered", "register", "", data, 200, "")
}

func TestAccessWebSocketShutdown(t *testing.T) {
	ctrl := NewAccessController()
	router := NewServer()
	ctrl.RegisterRoutes(router)
	url := accessWSURL(t, router)
	sockets := []*websocket.Conn{dialAccessWS(t, url), dialAccessWS(t, url)}
	// Complete one exchange, then leave both clients waiting for the next frame.
	for _, ws := range sockets {
		callAccessWS(t, ws, "idle", "register", "", gin.H{}, 400, "bad_request")
	}
	ctrl.CloseWebSockets()
	deadline := time.Now().Add(3 * time.Second)
	for _, ws := range sockets {
		_ = ws.SetReadDeadline(deadline)
		if _, _, err := ws.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure, websocket.CloseAbnormalClosure) {
			t.Fatalf("shutdown did not close the WebSocket: %v", err)
		}
	}
}

func TestAccessWebSocketCredentialRoles(t *testing.T) {
	s := newSimpleProductScenario(t, 1, 1)
	t.Setenv("NEXUS_CONTROL_ENABLED", "true")
	ws := dialAccessWS(t, accessWSURL(t, s.router))
	data := sessionBody(s, "roles")
	data["license_key"] = s.licenseKey
	callAccessWS(t, ws, "invalid", "register", testAdminToken, data, 400, "bad_request")
	first := callAccessWS(t, ws, "one", "activate", "", data, 200, "")
	nodeToken := first["node_token"].(string)
	if callAccessWS(t, ws, "two", "register", "", data, 200, "")["node_token"] != nil {
		t.Fatal("duplicate enrollment disclosed a node credential")
	}
	next := callAccessWS(t, ws, "three", "register", nodeToken, data, 200, "")
	if next["node_token"] == nil || next["node_token"] == nodeToken {
		t.Fatal("node credential did not rotate")
	}
	callAccessWS(t, ws, "four", "heartbeat", next["node_token"].(string), sessionBody(s, "roles"), 403, "session_invalid")
}
