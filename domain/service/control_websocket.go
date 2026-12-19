package service

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"nexus-core/global"
	"nexus-core/persistence/model"

	"github.com/gorilla/websocket"
)

type ControlCommandResponse struct {
	CommandID    uint            `json:"command_id"`
	Status       string          `json:"status"`
	Result       json.RawMessage `json:"result"`
	ErrorMessage *string         `json:"error_message,omitempty"`
}

type ControlWebSocketHub struct {
	mu          sync.RWMutex
	connections map[uint]*controlWebSocketConnection
	upgrader    websocket.Upgrader
}

type controlWebSocketConnection struct {
	identity nodeIdentity
	conn     *websocket.Conn
	writeMu  sync.Mutex
	mu       sync.Mutex
	pending  map[uint]chan ControlCommandResponse
}

var DefaultControlWebSocketHub = NewControlWebSocketHub()

func NewControlWebSocketHub() *ControlWebSocketHub {
	return &ControlWebSocketHub{
		connections: make(map[uint]*controlWebSocketConnection),
	}
}

func (h *ControlWebSocketHub) ServeHTTP(w http.ResponseWriter, r *http.Request, nodeID uint) error {
	if nodeID == 0 {
		return ErrBadRequest("node_id is required")
	}

	id := nodeFromContext(r.Context())
	if err := id.authorize(r.Context(), nodeID, nil); err != nil {
		return err
	}
	wsConn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return WrapInternal("upgrade websocket failed", err)
	}

	wsConn.SetReadLimit(1 << 20)
	conn := &controlWebSocketConnection{
		identity: id,
		conn:     wsConn,
		pending:  make(map[uint]chan ControlCommandResponse),
	}
	h.register(conn)
	defer h.unregister(id.bindingID, conn)
	defer wsConn.Close()

	for {
		var response ControlCommandResponse
		if err := wsConn.ReadJSON(&response); err != nil {
			return nil
		}
		if response.CommandID == 0 {
			continue
		}
		if h.get(id.bindingID) != conn {
			return nil
		}
		// Pending replies are checked by Dispatch against its command and this
		// connection's identity. Asynchronous replies need an owner-scoped lookup.
		if conn.deliver(response) {
			continue
		}
		var command model.ControlCommand
		err := global.DB.WithContext(r.Context()).
			Where("id = ? AND node_id = ? AND binding_id = ?", response.CommandID, nodeID, id.bindingID).Limit(1).Find(&command).Error
		if err == nil && command.ID == 0 {
			continue
		}
		if err == nil {
			err = applyControlCommandResponse(r.Context(), &command, response)
		}
		if err != nil && ErrorKindOf(err) == ErrorKindInternal {
			// Reconnect and submit the same receipt by command ID.
			return nil
		}
	}
}

func (h *ControlWebSocketHub) Dispatch(ctx context.Context, command *model.ControlCommand) error {
	conn := h.get(command.BindingID)
	if conn == nil {
		return ErrConflict("node websocket connection is not active")
	}

	serviceDef, err := NewControlService().getEnabledControlService(ctx, command.ServiceIdentifier)
	if err != nil {
		return err
	}
	if err := conn.identity.authorize(ctx, command.NodeID, serviceDef); err != nil {
		return err
	}
	payload, err := marshalControlDispatchMessage(command)
	if err != nil {
		return err
	}

	responseCh := conn.registerPending(command.ID)
	defer conn.unregisterPending(command.ID)

	if err := conn.write(payload); err != nil {
		return WrapInternal("send websocket control command failed", err)
	}

	timer := time.NewTimer(controlDispatchTimeout())
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return afterDispatch(WrapInternal("wait websocket control response canceled", ctx.Err()))
	case <-timer.C:
		message := "websocket control command timeout"
		now := time.Now()
		return afterDispatch(saveControlResult(WithAuditOperator(ctx, "system"), command, "timeout", "timeout", ControlCommandStatusTimeout, &message, []byte("{}"), &now))
	case response := <-responseCh:
		return afterDispatch(applyControlCommandResponse(conn.identity.withContext(ctx), command, response))
	}
}

func (h *ControlWebSocketHub) IsOnline(bindingID uint) bool {
	return h.get(bindingID) != nil
}

func (h *ControlWebSocketHub) register(conn *controlWebSocketConnection) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if old := h.connections[conn.identity.bindingID]; old != nil {
		_ = old.conn.Close()
	}
	h.connections[conn.identity.bindingID] = conn
}

func (h *ControlWebSocketHub) unregister(bindingID uint, conn *controlWebSocketConnection) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.connections[bindingID] == conn {
		delete(h.connections, bindingID)
	}
}

func (h *ControlWebSocketHub) get(bindingID uint) *controlWebSocketConnection {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.connections[bindingID]
}

func (c *controlWebSocketConnection) registerPending(commandID uint) chan ControlCommandResponse {
	ch := make(chan ControlCommandResponse, 1)
	c.mu.Lock()
	c.pending[commandID] = ch
	c.mu.Unlock()
	return ch
}

func (c *controlWebSocketConnection) unregisterPending(commandID uint) {
	c.mu.Lock()
	delete(c.pending, commandID)
	c.mu.Unlock()
}

func (c *controlWebSocketConnection) deliver(response ControlCommandResponse) bool {
	c.mu.Lock()
	ch := c.pending[response.CommandID]
	if ch != nil {
		delete(c.pending, response.CommandID)
	}
	c.mu.Unlock()

	if ch == nil {
		return false
	}
	ch <- response
	return true
}

func (c *controlWebSocketConnection) write(payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.conn.WriteMessage(websocket.TextMessage, payload)
}

func applyControlCommandResponse(ctx context.Context, command *model.ControlCommand, response ControlCommandResponse) error {
	if response.CommandID != command.ID {
		return ErrForbidden("control command mismatch")
	}
	if err := authorizeControlResponse(ctx, command); err != nil {
		return err
	}
	status, event, message := controlStatusFromResponse(response)
	return completeControlCommand(ctx, command, status, event, message, response.Result, nil)
}

func controlStatusFromResponse(response ControlCommandResponse) (int, string, *string) {
	status := strings.ToLower(strings.TrimSpace(response.Status))
	message := response.ErrorMessage

	switch status {
	case "", "success", "succeeded", "ok":
		return ControlCommandStatusSuccess, "succeeded", message
	case "running":
		return ControlCommandStatusRunning, "running", message
	case "timeout":
		if message == nil {
			text := "control command timeout"
			message = &text
		}
		return ControlCommandStatusTimeout, "timeout", message
	case "failed", "failure", "error":
		if message == nil {
			text := "control command failed"
			message = &text
		}
		return ControlCommandStatusFailed, "failed", message
	default:
		text := "invalid control command response status"
		return ControlCommandStatusFailed, "failed", &text
	}
}
