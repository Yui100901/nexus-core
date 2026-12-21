package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"nexus-core/domain/service"
	"nexus-core/global"
	"nexus-core/persistence/model"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/gin-gonic/gin"
)

type mqttBroker struct {
	ctx       context.Context
	dir       string
	addr      string
	prefix    string
	passwords map[string]string
}

func (b *mqttBroker) publisher() global.MQTTConfig {
	return global.MQTTConfig{BrokerURL: "tcp://" + b.addr, Username: "publisher", Password: b.passwords["publisher"], PublishTimeoutSeconds: 2}
}

// Use a private broker, never the developer's configured broker, accounts or topics.
func prepareMosquitto(t *testing.T) *mqttBroker {
	t.Helper()
	if os.Getenv("NEXUS_MQTT_INTEGRATION") == "" {
		t.Skip("Mosquitto integration disabled; set NEXUS_MQTT_INTEGRATION=1 and install mosquitto and mosquitto_passwd")
	}
	if os.Getenv("NEXUS_MQTT_INTEGRATION") != "1" {
		t.Fatal("NEXUS_MQTT_INTEGRATION must be 1 or unset")
	}
	for _, tool := range []string{"mosquitto", "mosquitto_passwd"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("required MQTT integration dependency: %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	t.Cleanup(cancel)
	// Mosquitto 2.0 prints its version in the usage text with exit code 3.
	out, _ := exec.CommandContext(ctx, "mosquitto", "-h").CombinedOutput()
	fields := strings.Fields(string(out))
	if len(fields) < 3 || fields[0] != "mosquitto" || fields[1] != "version" {
		t.Fatal("cannot identify Mosquitto version")
	}
	if want := os.Getenv("NEXUS_MQTT_BROKER_VERSION"); want != "" && fields[2] != want {
		t.Fatalf("Mosquitto version %s, expected %s", fields[2], want)
	}
	t.Log("Mosquitto", fields[2])
	dir := t.TempDir()
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	prefix := "nexus-test/" + rand.Text()
	passwords := map[string]string{"publisher": rand.Text(), "alpha": rand.Text(), "beta": rand.Text()}
	var users, acl strings.Builder
	for name, password := range passwords {
		fmt.Fprintf(&users, "%s:%s\n", name, password)
		fmt.Fprintf(&acl, "user %s\n", name)
		if name == "publisher" {
			fmt.Fprintf(&acl, "topic write %s/#\n", prefix)
		} else {
			fmt.Fprintf(&acl, "topic read %s/%s/#\ntopic read %s/barrier\n", prefix, name, prefix)
		}
	}
	// Hash the file in place so no password appears in command-line arguments.
	write("users", users.String())
	hash := exec.CommandContext(ctx, "mosquitto_passwd", "-U", "users")
	hash.Dir = dir
	if err := hash.Run(); err != nil {
		t.Fatalf("create temporary MQTT users: %v", err)
	}
	write("acl", acl.String())
	socket, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := socket.Addr().(*net.TCPAddr)
	if err := socket.Close(); err != nil {
		t.Fatal(err)
	}
	write("test.conf", fmt.Sprintf("listener %d 127.0.0.1\nallow_anonymous false\npassword_file users\nacl_file acl\npersistence false\n", addr.Port))
	return &mqttBroker{ctx: ctx, dir: dir, addr: addr.String(), prefix: prefix, passwords: passwords}
}

func (b *mqttBroker) start(t *testing.T) func() {
	t.Helper()
	cmd := exec.CommandContext(b.ctx, "mosquitto", "-c", "test.conf")
	cmd.Dir = b.dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	stop := sync.OnceFunc(func() {
		_ = cmd.Process.Kill()
		<-done
	})
	t.Cleanup(stop)
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		select {
		case <-done:
			t.Fatal("Mosquitto stopped during startup; run as a non-root user")
		case <-time.After(20 * time.Millisecond):
		}
		conn, err := net.DialTimeout("tcp", b.addr, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return stop
		}
	}
	t.Fatal("Mosquitto startup timed out")
	return nil
}

func subscribeMQTTNode(t *testing.T, broker, user, password, filter string) (paho.Client, <-chan paho.Message) {
	t.Helper()
	options := paho.NewClientOptions().AddBroker(broker).SetUsername(user).SetPassword(password).
		SetClientID(user + "-" + rand.Text()).SetConnectTimeout(2 * time.Second).SetAutoReconnect(false).SetOrderMatters(true)
	ctx := t.Context()
	client := paho.NewClient(options)
	if tok := client.Connect(); !tok.WaitTimeout(3*time.Second) || tok.Error() != nil {
		t.Fatalf("MQTT connect %s: %v", user, tok.Error())
	}
	t.Cleanup(func() { client.Disconnect(100) })
	inbox := make(chan paho.Message, 16)
	tok := client.Subscribe(filter, 1, func(_ paho.Client, msg paho.Message) {
		select {
		case inbox <- msg:
		case <-ctx.Done():
		}
	})
	if !tok.WaitTimeout(3*time.Second) || tok.Error() != nil || tok.(*paho.SubscribeToken).Result()[filter] != 1 {
		t.Fatalf("MQTT SUBACK missing or QoS 1 denied for %s", user)
	}
	return client, inbox
}

// TestMQTTBrokerEndToEnd exercises native device access and remote control with separate brokers.
func TestMQTTBrokerEndToEnd(t *testing.T) {
	broker := prepareMosquitto(t)
	t.Run("Access", testMQTTAccess)
	t.Run("Secure", testSecureBroker)
	t.Run("SecureClient", testSecureClientBrokerRestart)
	stop := broker.start(t)
	mqtt := broker.publisher()
	s := newSimpleProductScenario(t, 2, 2)
	cfg := global.GetConfig()
	saveMQTT, saveControl := cfg.MQTT, cfg.Control
	t.Cleanup(func() { cfg.MQTT, cfg.Control = saveMQTT, saveControl })
	cfg.MQTT = mqtt
	cfg.Control.DispatchMaxRetries = 1
	server := httptest.NewServer(defaultRoutes(t))
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 8 * time.Second
	request := func(token, method, path string, body any) map[string]any {
		t.Helper()
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var result CommonResponse
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || resp.StatusCode != 200 || result.Code != 200 {
			t.Fatalf("%s %s: HTTP %d code %d (%v)", method, path, resp.StatusCode, result.Code, err)
		}
		row, ok := result.Data.(map[string]any)
		if !ok {
			t.Fatalf("%s %s: response data missing", method, path)
		}
		return row
	}
	type device struct {
		user, token string
		id          float64
		input       gin.H
		inbox       <-chan paho.Message
	}
	devices := []*device{{user: "alpha"}, {user: "beta"}}
	for _, d := range devices {
		d.input = gin.H{"product_id": s.productID, "version_code": "1.0.0", "license_key": s.licenseKey, "device_code": d.user}
		node := request("", "POST", "/access/register", d.input)
		d.id, d.token = node["node_id"].(float64), node["node_token"].(string)
	}
	subscribe := func() {
		for _, d := range devices {
			// Request the full test namespace. Each account's ACL must still isolate its messages.
			_, d.inbox = subscribeMQTTNode(t, mqtt.BrokerURL, d.user, broker.passwords[d.user], broker.prefix+"/#")
		}
	}
	subscribe()
	heartbeat := func(d *device, ids ...any) {
		t.Helper()
		beat := request("", "POST", "/access/heartbeat", d.input)
		pending := beat["pending_control"].(map[string]any)
		if beat["online"] != true || pending["count"] != float64(len(ids)) || !slices.Equal(pending["command_ids"].([]any), ids) {
			t.Fatalf("%s unexpected heartbeat pending: %v", d.user, pending)
		}
	}
	topic := func(d *device, name string) string { return broker.prefix + "/" + d.user + "/" + name }
	for name, product := range map[string]any{"global_check": nil, "product_check": s.productID} {
		request(testAdminToken, "POST", "/control-services", gin.H{
			"identifier": name, "name": name, "product_id": product, "service_type": "command",
		})
		for _, d := range devices {
			heartbeat(d)
			request(d.token, "POST", "/node-capabilities", gin.H{
				"node_id": d.id, "service_identifier": name, "protocol": "mqtt", "endpoint": topic(d, name),
				"schema": gin.H{"fields": gin.H{"label": gin.H{"source": "note", "type": "string", "required": true}}},
			})
		}
	}
	dispatch := func(d *device, name string) map[string]any {
		t.Helper()
		return request(testAdminToken, "POST", "/control-commands", gin.H{"node_id": d.id, "service_identifier": name, "payload": gin.H{"note": "ready"}})
	}
	events := func(id float64, want ...string) {
		t.Helper()
		var got []string
		if err := global.DB.Model(&model.ControlCommandLog{}).Where("command_id = ?", uint(id)).Order("id").Pluck("event", &got).Error; err != nil || !slices.Equal(got, want) {
			t.Fatalf("command %.0f events %v, expected %v (%v)", id, got, want, err)
		}
	}
	receive := func(d *device) paho.Message {
		t.Helper()
		select {
		case msg := <-d.inbox:
			return msg
		case <-time.After(3 * time.Second):
			t.Fatalf("MQTT receive timeout for %s", d.user)
		}
		return nil
	}
	// Barrier packets confirm both subscriptions are live and drain earlier deliveries in order.
	// This avoids treating a short period of silence as proof of correct routing.
	barrier := func() {
		t.Helper()
		marker := broker.prefix + "/barrier"
		if err := service.DefaultMQTTPublisher.Publish(t.Context(), marker, []byte("sync")); err != nil {
			t.Fatal(err)
		}
		for _, d := range devices {
			if msg := receive(d); msg.Topic() != marker || string(msg.Payload()) != "sync" {
				t.Fatalf("duplicate or misrouted message for %s", d.user)
			}
			heartbeat(d)
		}
	}
	success := func(d *device, name string) {
		t.Helper()
		cmd := dispatch(d, name)
		id := cmd["id"].(float64)
		if cmd["status"] != float64(service.ControlCommandStatusSent) {
			t.Fatalf("command %.0f not sent: %v", id, cmd["status"])
		}
		msg := receive(d)
		want := map[string]any{"command_id": id, "node_id": d.id, "service_identifier": name, "payload": map[string]any{"label": "ready"}}
		var packet map[string]any
		if json.Unmarshal(msg.Payload(), &packet) != nil || !reflect.DeepEqual(packet, want) || msg.Qos() != 1 || msg.Retained() || msg.Topic() != topic(d, name) {
			t.Fatal("unexpected MQTT topic, QoS, retain flag, identity or parameter mapping")
		}
		heartbeat(d, id)
		for _, other := range devices {
			if other != d {
				heartbeat(other)
			}
		}
		path := "/control-commands/" + uintString(uint(id))
		receipt := gin.H{"status": "success", "result": gin.H{"ack": true}}
		for range 2 {
			out := request(d.token, "POST", path+"/complete", receipt)
			if out["status"] != float64(service.ControlCommandStatusSuccess) || out["id"] != id {
				t.Fatal("unexpected receipt status or ID")
			}
		}
		final := request(testAdminToken, "GET", path, nil)
		if final["status"] != float64(service.ControlCommandStatusSuccess) || final["result"].(map[string]any)["ack"] != true {
			t.Fatal("receipt not persisted")
		}
		events(id, "created", "sent", "succeeded")
		barrier()
		t.Logf("%s %s: QoS 1, pending 0 -> 1 -> 0, one final event for duplicate receipts", d.user, name)
	}
	failure := func(reason string) {
		t.Helper()
		cmd := dispatch(devices[0], "global_check")
		id := cmd["id"].(float64)
		saved := request(testAdminToken, "GET", "/control-commands/"+uintString(uint(id)), nil)
		if cmd["status"] != float64(service.ControlCommandStatusFailed) || saved["status"] != cmd["status"] ||
			saved["error_message"] != "connect mqtt broker failed" {
			t.Fatalf("%s was not recorded as MQTT connection failure", reason)
		}
		events(id, "created", "sent", "retry", "failed")
		heartbeat(devices[0])
		t.Logf("%s: failed after one retry, no pending command", reason)
	}
	success(devices[0], "global_check")
	success(devices[1], "product_check")
	cfg.MQTT.Password = rand.Text()
	failure("invalid publisher password")
	cfg.MQTT = mqtt
	barrier()
	success(devices[0], "product_check")
	stop()
	failure("broker stopped")
	broker.start(t)
	subscribe()
	success(devices[1], "global_check")

	// Scope is reversible. A completed unbind permanently retires only the
	// affected commands, retaining the original dispatch and audit trail.
	d := devices[0]
	one := dispatch(d, "global_check")["id"].(float64)
	receive(d)
	two := dispatch(d, "product_check")["id"].(float64)
	receive(d)
	heartbeat(d, two, one)
	path := "/licenses/" + uintString(s.licenseID) + "/service-scope"
	request(testAdminToken, "PUT", path, scopeSelection("allowlist", "global_check"))
	heartbeat(d, one)
	request(testAdminToken, "PUT", path, scopeSelection("none"))
	heartbeat(d)
	request(testAdminToken, "PUT", path, scopeSelection("all"))
	heartbeat(d, two, one)
	request(d.token, "POST", "/control-commands/"+uintString(uint(one))+"/complete", gin.H{"status": "success"})
	heartbeat(d, two)
	binding := gin.H{"node_id": d.id, "license_id": s.licenseID}
	restore := injectControlAuditFailure(t, "NEW.action='invalidate'")
	expectStatus(t, s.router, testAdminToken, "DELETE", "/node-bindings", binding, 500)
	restore()
	events(two, "created", "sent")
	heartbeat(d, two)
	doJSON(t, s.router, "DELETE", "/node-bindings", binding)
	events(one, "created", "sent", "succeeded")
	events(two, "created", "sent", "invalidated")
	other := devices[1]
	heartbeat(other)
}
