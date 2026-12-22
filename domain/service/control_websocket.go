package service

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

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
	service     *ControlService
	done        chan struct{}
	active      sync.WaitGroup
	mu          sync.RWMutex
	connections map[uint]*controlWebSocketConnection
	upgrader    websocket.Upgrader
}

type controlWebSocketConnection struct {
	identity nodeIdentity
	cancel   context.CancelFunc
	conn     *websocket.Conn
	writeMu  sync.Mutex
	mu       sync.Mutex
	pending  map[uint]chan ControlCommandResponse
}

// DefaultControlWebSocketHub is reserved for legacy standalone services.
var DefaultControlWebSocketHub = NewControlWebSocketHub()

func NewControlWebSocketHub() *ControlWebSocketHub {
	return newControlWebSocketHub(nil)
}

func (s *ControlService) webSockets() *ControlWebSocketHub {
	if s.rt == nil {
		return DefaultControlWebSocketHub
	}
	return s.rt.controlHub
}

// ServeWebSocket registers a node on the same hub used for command dispatch.
func (s *ControlService) ServeWebSocket(w http.ResponseWriter, r *http.Request, nodeID uint) error {
	return s.webSockets().ServeHTTP(w, r, nodeID)
}

func newControlWebSocketHub(rt *Runtime) *ControlWebSocketHub {
	return &ControlWebSocketHub{
		service:     rt.Control(),
		done:        make(chan struct{}),
		connections: make(map[uint]*controlWebSocketConnection),
	}
}

// CloseControlWebSockets drains hijacked handlers before the runtime's database
// is closed. net/http.Shutdown does not wait for upgraded connections.
func (r *Runtime) CloseControlWebSockets() {
	if r == nil || r.controlHub == nil {
		return
	}
	h := r.controlHub
	h.mu.Lock()
	connections := h.connections
	if connections != nil {
		h.connections = nil
		close(h.done)
	}
	h.mu.Unlock()

	for _, conn := range connections {
		conn.close()
	}
	h.active.Wait()
}

func (h *ControlWebSocketHub) ServeHTTP(w http.ResponseWriter, r *http.Request, nodeID uint) error {
	if nodeID == 0 {
		return ErrBadRequest("node_id is required")
	}

	select {
	case <-h.done:
		return ErrConflict("control websocket hub is closed")
	default:
	}

	id := nodeFromContext(r.Context())
	if err := h.service.authorizeNode(r.Context(), id, nodeID, nil); err != nil {
		return err
	}
	wsConn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return WrapInternal("upgrade websocket failed", err)
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer wsConn.Close()
	wsConn.SetReadLimit(1 << 20)
	conn := &controlWebSocketConnection{
		identity: id,
		cancel:   cancel,
		conn:     wsConn,
		pending:  make(map[uint]chan ControlCommandResponse),
	}
	if !h.register(conn) {
		return nil // Shutdown raced with the upgrade.
	}
	defer h.active.Done()
	defer h.unregister(id.bindingID, conn)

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
		err := h.service.rt.db().WithContext(ctx).
			Where("id = ? AND node_id = ? AND binding_id = ?", response.CommandID, nodeID, id.bindingID).Limit(1).Find(&command).Error
		if err == nil && command.ID == 0 {
			continue
		}
		if err == nil {
			err = h.service.applyControlCommandResponse(ctx, &command, response)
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

	serviceDef, err := h.service.getEnabledControlService(ctx, command.ServiceIdentifier)
	if err != nil {
		return err
	}
	if err := h.service.authorizeNode(ctx, conn.identity, command.NodeID, serviceDef); err != nil {
		return err
	}
	payload, err := marshalControlDispatchMessage(command)
	if err != nil {
		return err
	}

	responseCh := conn.registerPending(command.ID)
	defer conn.unregisterPending(command.ID)

	if err := conn.write(payload); err != nil {
		select {
		case <-h.done:
			// A shutdown can interrupt a write after bytes reached the node.
			return afterDispatch(WrapInternal("control websocket hub is closed", err))
		default:
			return WrapInternal("send websocket control command failed", err)
		}
	}

	timer := time.NewTimer(h.service.controlDispatchTimeout())
	defer timer.Stop()

	select {
	case <-h.done:
		// The command may already have run. Keep it eligible for a receipt.
		return afterDispatch(ErrInternal("control websocket hub is closed"))
	case <-ctx.Done():
		return afterDispatch(WrapInternal("wait websocket control response canceled", ctx.Err()))
	case <-timer.C:
		message := "websocket control command timeout"
		now := time.Now()
		return afterDispatch(h.service.saveControlResult(WithAuditOperator(ctx, "system"), command, "timeout", "timeout", ControlCommandStatusTimeout, &message, []byte("{}"), &now))
	case response := <-responseCh:
		return afterDispatch(h.service.applyControlCommandResponse(conn.identity.withContext(ctx), command, response))
	}
}

func (h *ControlWebSocketHub) IsOnline(bindingID uint) bool {
	return h.get(bindingID) != nil
}

func (h *ControlWebSocketHub) register(conn *controlWebSocketConnection) bool {
	h.mu.Lock()
	// Shutdown detaches the map under this same lock before waiting.
	if h.connections == nil {
		h.mu.Unlock()
		return false
	}
	h.active.Add(1)
	old := h.connections[conn.identity.bindingID]
	h.connections[conn.identity.bindingID] = conn
	h.mu.Unlock()
	if old != nil {
		old.close()
	}
	return true
}

func (c *controlWebSocketConnection) close() {
	c.cancel()
	_ = c.conn.Close()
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

func (s *ControlService) applyControlCommandResponse(ctx context.Context, command *model.ControlCommand, response ControlCommandResponse) error {
	if response.CommandID != command.ID {
		return ErrForbidden("control command mismatch")
	}
	if err := s.authorizeControlResponse(ctx, command); err != nil {
		return err
	}
	status, event, message := controlStatusFromResponse(response)
	return s.completeControlCommand(ctx, command, status, event, message, response.Result, nil)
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
