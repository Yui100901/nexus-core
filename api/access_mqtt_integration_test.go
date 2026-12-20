package api

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nexus-core/global"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/gin-gonic/gin"
)

// Run inside TestMQTTBrokerEndToEnd so the same CI job exercises both MQTT paths.
func testMQTTAccess(t *testing.T) {
	broker := prepareMosquitto(t)
	var acl strings.Builder
	fmt.Fprintf(&acl, "user publisher\ntopic read %s/+/request\ntopic write %s/+/response\n", broker.prefix, broker.prefix)
	for _, user := range []string{"alpha", "beta"} {
		fmt.Fprintf(&acl, "user %s\ntopic write %s/%s/request\ntopic read %s/%s/response\n", user, broker.prefix, user, broker.prefix, user)
	}
	if err := os.WriteFile(filepath.Join(broker.dir, "acl"), []byte(acl.String()), 0600); err != nil {
		t.Fatal(err)
	}
	stop := broker.start(t)
	s := newSimpleProductScenario(t, 2, 1)
	t.Setenv("NEXUS_CONTROL_ENABLED", "false")
	t.Setenv("NEXUS_ACCESS_CONCURRENCY", "1")
	t.Setenv("NEXUS_ACCESS_QUEUE_SIZE", "0")
	t.Setenv("NEXUS_MQTT_ACCESS_PASSWORD", broker.passwords["publisher"])
	old := WebEngine
	t.Cleanup(func() { WebEngine = old })
	WebEngine = NewServer()
	controller := RegisterDefaultRoutes()
	s.router = WebEngine
	cfg := global.MQTTAccessConfig{
		Enabled: true, BrokerURL: "tcp://" + broker.addr, ClientID: "nexus-access-integration",
		Username: "publisher", Password: broker.passwords["publisher"], TopicPrefix: broker.prefix,
	}
	type device struct {
		client paho.Client
		inbox  <-chan paho.Message
		base   string
	}
	connect := func(user string) device {
		t.Helper()
		// Deliberately subscribe broadly. The ACL must only deliver our responses.
		client, inbox := subscribeMQTTNode(t, cfg.BrokerURL, user, broker.passwords[user], broker.prefix+"/#")
		return device{client, inbox, broker.prefix + "/" + user}
	}
	publish := func(client paho.Client, target device, id, op, token string, data gin.H, qos byte, retain bool) {
		t.Helper()
		raw, err := json.Marshal(gin.H{"request_id": id, "op": op, "data": data, "token": token})
		if err != nil {
			t.Fatal(err)
		}
		if tok := client.Publish(target.base+"/request", qos, retain, raw); !tok.WaitTimeout(2*time.Second) || tok.Error() != nil {
			t.Fatalf("publish %s: %v", id, tok.Error())
		}
	}
	request := func(d device, id, op, token string, data gin.H, want int, reason string) gin.H {
		t.Helper()
		publish(d.client, d, id, op, token, data, 1, false)
		select {
		case msg := <-d.inbox:
			var r accessTestReply
			if msg.Topic() != d.base+"/response" || msg.Qos() != 1 || msg.Retained() || json.Unmarshal(msg.Payload(), &r) != nil {
				t.Fatal("misrouted or malformed MQTT access response")
			}
			return r.check(t, id, op, want, reason)
		case <-time.After(3 * time.Second):
			t.Fatalf("timeout waiting for %s", id)
		}
		return nil
	}
	key := func(user string) gin.H {
		body := sessionBody(s, user)
		body["license_key"] = s.licenseKey
		return body
	}
	// The listener starts asynchronously. Probe with non-mutating invalid requests
	// instead of assuming that a fixed delay is enough for the SUBACK.
	waitReady := func(d device, id string) {
		t.Helper()
		for range 40 {
			publish(d.client, d, id, "heartbeat", "", sessionBody(s, "alpha"), 1, false)
			select {
			case msg := <-d.inbox:
				var r accessTestReply
				if json.Unmarshal(msg.Payload(), &r) != nil || r.RequestID != id || r.Code != 400 {
					t.Fatal("unexpected message before probe response")
				}
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
		t.Fatal("MQTT listener failed to subscribe")
	}
	alpha, beta := connect("alpha"), connect("beta")
	// Simulate an old retained message left on the broker before access starts.
	publish(alpha.client, alpha, "stale", "register", "", key("stale"), 1, true)
	ctx, cancel := context.WithCancel(t.Context())
	done, err := controller.StartMQTTAccess(ctx, cfg)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("MQTT listener did not shut down")
		}
	})
	waitReady(alpha, "probe-start")
	publish(beta.client, alpha, "forged", "register", "", key("forged"), 1, false)
	publish(alpha.client, alpha, "qos0", "register", "", key("qos0"), 0, false)
	body := key("alpha")
	body["request_session"] = true
	reg := request(alpha, "first", "activate", "", body, 200, "")
	token, _ := reg["session_token"].(string)
	if token == "" || reg["node_token"] != nil || reg["binding_established"] != true || reg["current_node_count"] != float64(1) || reg["expired_at"] == nil {
		t.Fatal("unexpected first activation, credentials or stale binding")
	}
	again := request(alpha, "second", "activate", "", key("alpha"), 200, "")
	if again["binding_established"] != false || again["expired_at"] != reg["expired_at"] {
		t.Fatal("re-activation changed the binding or expiry")
	}
	// The same request ID on another channel is independent.
	request(beta, "first", "register", "", key("beta"), 200, "")
	ws := dialAccessWS(t, accessWSURL(t, s.router))
	callAccessWS(t, ws, "ws", "heartbeat", token, sessionBody(s, "alpha"), 200, "")
	expectStatus(t, s.router, token, "POST", sessionBeatPath, sessionBody(s, "alpha"), 200)
	rotated := activateSession(t, s, "alpha", token)
	request(alpha, "old", "heartbeat", token, sessionBody(s, "alpha"), 403, "session_invalid")
	request(alpha, "session", "heartbeat", rotated, sessionBody(s, "alpha"), 200, "")
	request(beta, "busy", "heartbeat", "", key("beta"), 409, "seat_limit_reached")
	if !controller.gate.acquire(ctx) {
		t.Fatal("could not reserve shared access slot")
	}
	expectStatus(t, s.router, rotated, "POST", sessionBeatPath, sessionBody(s, "alpha"), 503)
	callAccessWS(t, ws, "full", "heartbeat", rotated, sessionBody(s, "alpha"), 503, "service_overloaded")
	request(alpha, "full", "heartbeat", "", key("alpha"), 503, "service_overloaded")
	<-controller.gate.active
	stop()
	broker.start(t)
	alpha = connect("alpha")
	waitReady(alpha, "probe-reconnect")
	request(alpha, "reconnect", "heartbeat", "", key("alpha"), 200, "")
	license := "/licenses/" + uintString(s.licenseID)
	doJSON(t, s.router, "POST", license+"/force-offline", nil)
	// Replaying the prior activation must neither reopen the gate nor return a stale grant.
	publish(alpha.client, alpha, "second", "activate", "", key("alpha"), 1, false)
	request(alpha, "offline", "heartbeat", "", key("alpha"), 403, "license_forced_offline")
	request(alpha, "revoked", "heartbeat", rotated, sessionBody(s, "alpha"), 403, "session_invalid")
	request(alpha, "resume", "register", "", key("alpha"), 200, "")
	request(alpha, "online", "heartbeat", "", key("alpha"), 200, "")

	// Administrative changes must affect a device without any broker reconnect.
	doJSON(t, s.router, "POST", license+"/renew", gin.H{"extra_hours": -25, "operation_id": "shorten"})
	request(alpha, "expired", "heartbeat", "", key("alpha"), 409, "license_expired")
	doJSON(t, s.router, "POST", license+"/renew", gin.H{"extra_hours": 24, "operation_id": "renew"})
	request(alpha, "renewed", "heartbeat", "", key("alpha"), 200, "")
	doJSON(t, s.router, "POST", "/nodes/"+uintString(s.nodes["alpha"])+"/ban", gin.H{"reason": "test"})
	request(alpha, "banned", "heartbeat", "", key("alpha"), 403, "node_banned")
}
