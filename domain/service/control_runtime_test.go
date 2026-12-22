package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nexus-core/global"

	"github.com/gorilla/websocket"
)

func TestControlRuntimeIsolation(t *testing.T) {
	t.Setenv("NEXUS_CONTROL_ENABLED", "true")
	ctx := t.Context()
	pubA, pubB := &fakeMQTTPublisher{}, &fakeMQTTPublisher{}
	a := NewRuntime(newControlFlowDB(t), &global.Config{Control: global.ControlConfig{DispatchTimeoutSeconds: 17}}, WithMQTTPublisher(pubA))
	b := NewRuntime(newControlFlowDB(t), &global.Config{}, WithMQTTPublisher(pubB))
	// Changes to process defaults cannot silently change a running service.
	t.Setenv("NEXUS_CONTROL_ENABLED", "false")
	if !a.ControlEnabled() || !b.ControlEnabled() || ControlEnabled() {
		t.Fatal("the control switch was not captured at startup")
	}
	_, nodeA, identityA := prepareRuntimeTarget(t, ctx, a)
	_, nodeB, identityB := prepareRuntimeTarget(t, ctx, b)
	if nodeA != nodeB || nodeFromContext(identityA).bindingID != nodeFromContext(identityB).bindingID {
		t.Fatal("test requires overlapping node and binding IDs")
	}
	if a.Control().controlDispatchTimeout() != 17*time.Second || b.Control().controlDispatchTimeout() != 5*time.Second {
		t.Fatal("control dispatch timeout was shared")
	}
	topic := "test/a"
	capability := ReportNodeCapabilityCommand{NodeID: nodeA, ServiceIdentifier: "restart_process", Protocol: "mqtt", Endpoint: &topic, Schema: json.RawMessage(`{}`)}
	_, err := b.Control().ReportNodeCapability(identityA, capability)
	assertAppError(t, err, ErrorKindForbidden)
	if _, err := a.Control().ReportNodeCapability(identityA, capability); err != nil {
		t.Fatal(err)
	}
	cmd, err := a.Control().CreateControlCommand(ctx, CreateControlCommand{NodeID: nodeA, ServiceIdentifier: capability.ServiceIdentifier, Payload: json.RawMessage(`{}`)})
	if err != nil || pubA.topic != topic || pubB.topic != "" {
		t.Fatalf("unexpected MQTT dispatch: %v, topics %q and %q", err, pubA.topic, pubB.topic)
	}
	receipt := CompleteControlCommandCommand{CommandID: cmd.ID, Status: "success"}
	_, err = a.Control().CompleteControlCommand(identityB, receipt)
	assertAppError(t, err, ErrorKindForbidden)
	_, err = b.Control().GetControlCommandByID(ctx, cmd.ID)
	assertAppError(t, err, ErrorKindNotFound)
	if saved, err := a.Control().CompleteControlCommand(identityA, receipt); err != nil || saved.Status != ControlCommandStatusSuccess {
		t.Fatalf("receipt was not saved in the issuing runtime: %v", err)
	}
}

func TestControlRuntimeWebSocketShutdown(t *testing.T) {
	t.Setenv("NEXUS_CONTROL_ENABLED", "true")
	ctx := t.Context()
	rt := NewRuntime(newControlFlowDB(t), &global.Config{Control: global.ControlConfig{DispatchTimeoutSeconds: 60}})
	t.Cleanup(rt.CloseControlWebSockets)
	other := NewRuntime(newControlFlowDB(t), &global.Config{})
	_, nodeID, nodeCtx := prepareRuntimeTarget(t, ctx, rt)
	s := rt.Control()
	_, err := s.ReportNodeCapability(nodeCtx, ReportNodeCapabilityCommand{NodeID: nodeID, ServiceIdentifier: "restart_process", Protocol: "websocket", Schema: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := s.ServeWebSocket(w, r.WithContext(nodeCtx), nodeID); err != nil {
			t.Errorf("serve WS: %v", err)
		}
	}))
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	binding := nodeFromContext(nodeCtx).bindingID
	deadline := time.Now().Add(5 * time.Second)
	for !rt.controlHub.IsOnline(binding) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !rt.controlHub.IsOnline(binding) || other.controlHub.IsOnline(binding) {
		t.Fatal("the connection was not registered exclusively in its runtime")
	}
	result := make(chan *ControlCommandData, 1)
	go func() {
		command, err := rt.Control().CreateControlCommand(ctx, CreateControlCommand{NodeID: nodeID, ServiceIdentifier: "restart_process", Payload: json.RawMessage(`{}`)})
		if err != nil {
			t.Errorf("dispatch: %v", err)
		}
		result <- command
	}()
	var message ControlDispatchMessage
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := conn.ReadJSON(&message); err != nil {
		t.Fatal(err)
	}

	// Shutdown may run both as an HTTP callback and as final cleanup.
	stopped := make(chan struct{}, 2)
	for range 2 {
		go func() { rt.CloseControlWebSockets(); stopped <- struct{}{} }()
	}
	for range 2 {
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("control WebSocket did not drain")
		}
	}
	if rt.controlHub.IsOnline(binding) {
		t.Fatal("closed hub retained a connection")
	}
	req := httptest.NewRequestWithContext(nodeCtx, http.MethodGet, "/", nil)
	assertAppError(t, s.ServeWebSocket(httptest.NewRecorder(), req, nodeID), ErrorKindConflict)
	select {
	case command := <-result:
		if command == nil || command.ID != message.CommandID || !command.ReceiptPending {
			t.Fatal("shutdown lost a pending receipt")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dispatch still waiting after shutdown")
	}
	_, err = s.CompleteControlCommand(nodeCtx, CompleteControlCommandCommand{CommandID: message.CommandID, Status: "success"})
	if err != nil {
		t.Fatalf("receipt cannot be resubmitted after disconnect: %v", err)
	}
}
