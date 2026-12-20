package api

import (
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"

	"nexus-core/global"
)

func TestMQTTAccessConfiguration(t *testing.T) {
	t.Setenv("NEXUS_MQTT_ACCESS_PASSWORD", "test-only")
	c := NewAccessController()
	done, err := c.StartMQTTAccess(t.Context(), global.MQTTAccessConfig{})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	default:
		t.Fatal("disabled listener did not stop")
	}
	cfg := global.MQTTAccessConfig{Enabled: true, Username: "server", Password: "overridden"}
	for _, broker := range []string{"ssl://broker.example.com:8883", "tcp://127.0.0.1:1883", "tcp://[::1]:1883"} {
		cfg.BrokerURL = broker
		if err := validateMQTTAccess(&cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.ClientID != "nexus-core-access" || cfg.TopicPrefix != "nexus/access/v1" || cfg.Password != "test-only" {
			t.Fatal("unexpected defaults or environment override")
		}
	}
	for _, broker := range []string{"", "tcp://broker.example.com:1883", "tcp://192.0.2.1:1883", "ssl://broker", "ssl://:8883", "ssl://broker:0", "ssl://broker:65536", "ws://127.0.0.1:1883", "ssl://user:test-only@broker:8883", "ssl://broker:8883/path", "ssl://broker:8883?test-only", "ssl://broker:8883#test-only"} {
		invalid := cfg
		invalid.BrokerURL = broker
		if _, err := c.StartMQTTAccess(t.Context(), invalid); err == nil || strings.Contains(err.Error(), "test-only") {
			t.Fatal("invalid broker accepted or secret exposed")
		}
	}
	for _, prefix := range []string{"/access", "access/", "access//v1", "access/+", "access/#", "access/system name", strings.Repeat("z", 65), strings.Repeat("a/", 130) + "z"} {
		invalid := cfg
		invalid.TopicPrefix = prefix
		if err := validateMQTTAccess(&invalid); err == nil {
			t.Errorf("accepted prefix %q", prefix)
		}
	}
	invalid := cfg
	invalid.ClientID = "a/b"
	if err := validateMQTTAccess(&invalid); err == nil {
		t.Error("accepted invalid client ID")
	}
	invalid = cfg
	invalid.Username = " "
	if err := validateMQTTAccess(&invalid); err == nil {
		t.Error("accepted blank username")
	}
	t.Setenv("NEXUS_MQTT_ACCESS_PASSWORD", "")
	if err := validateMQTTAccess(&cfg); err == nil {
		t.Error("fell back to file password with empty environment override")
	}
}

type accessMessage struct {
	paho.Message
	topic    string
	qos      byte
	retained bool
	payload  []byte
}

func (m accessMessage) Topic() string   { return m.topic }
func (m accessMessage) Qos() byte       { return m.qos }
func (m accessMessage) Retained() bool  { return m.retained }
func (m accessMessage) Payload() []byte { return m.payload }

func TestMQTTAccessTopicBoundary(t *testing.T) {
	msg := accessMessage{topic: "v1/Alpha_1-test/request", qos: 1, payload: make([]byte, maxAccessFrame)}
	if got := mqttAccessChannel("v1", msg); got != "Alpha_1-test" {
		t.Fatalf("channel = %q", got)
	}
	for _, topic := range []string{"v1//request", "v1/+/request", "v1/#/request", "v1/a/b/request", "v1/../request", "other/alpha/request", "v1/alpha/response", "v1/alpha/request/more", "v1/" + strings.Repeat("x", 65) + "/request"} {
		invalid := msg
		invalid.topic = topic
		if got := mqttAccessChannel("v1", invalid); got != "" {
			t.Errorf("accepted %q", topic)
		}
	}
	for _, change := range []func(*accessMessage){
		func(m *accessMessage) { m.qos = 0 },
		func(m *accessMessage) { m.retained = true },
		func(m *accessMessage) { m.payload = make([]byte, maxAccessFrame+1) },
	} {
		invalid := msg
		change(&invalid)
		if mqttAccessChannel("v1", invalid) != "" {
			t.Error("accepted invalid delivery")
		}
	}
}

func TestMQTTAccessDuplicateWindow(t *testing.T) {
	r := mqttRecent{expires: make(map[string]time.Time)}
	now := time.Now()
	if r.duplicate("a", "first", now) || r.duplicate("b", "first", now) || !r.duplicate("a", "first", now.Add(time.Second)) {
		t.Fatal("duplicate check must be channel scoped")
	}
	now = now.Add(time.Minute)
	if r.duplicate("a", "first", now) || len(r.queue) != 1 {
		t.Fatal("expired entries were not evicted")
	}
	for i := range mqttRequestLimit {
		if r.duplicate("a", strconv.Itoa(i), now) {
			t.Fatal("rejected fresh id")
		}
	}
	if len(r.queue) != mqttRequestLimit || len(r.expires) != mqttRequestLimit || r.duplicate("a", "first", now) {
		t.Fatal("unexpected duplicate cache bounds or order")
	}
}

func TestMQTTAccessShutdownDuringHandshake(t *testing.T) {
	t.Setenv("NEXUS_MQTT_ACCESS_PASSWORD", "test-only")
	ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done, err := NewAccessController().StartMQTTAccess(ctx, global.MQTTAccessConfig{
		Enabled: true, BrokerURL: "tcp://" + ln.Addr().String(), Username: "server",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ln.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	conn, err := ln.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("listener stuck waiting for CONNACK")
	}
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, conn); err != nil {
		if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
			t.Error("broker connection still open after shutdown")
		}
	}
}
