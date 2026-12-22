package api

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

// AccessWebSocket accepts device operations independently of remote control.
// @Summary WebSocket device registration, activation and heartbeat
// @Description Send one JSON text frame per operation. See docs/native-access.md for authentication, request_id and replies.
// @Tags access
// @Success 101 "Switching Protocols"
// @Failure 400 "Invalid WebSocket handshake or query parameters"
// @Failure 403 "Origin rejected"
// @Security
// @Router /access/ws [get]
func (c *AccessController) AccessWebSocket(ctx *gin.Context) {
	if ctx.Request.URL.RawQuery != "" || ctx.Request.URL.ForceQuery || !websocket.IsWebSocketUpgrade(ctx.Request) {
		BadRequest(ctx, "WebSocket upgrade without query parameters required")
		return
	}
	// net/http stops tracking an upgraded connection. Serialize admission
	// with CloseWebSockets so Wait never races a newly accepted handler.
	c.wsMu.Lock()
	if c.wsContext.Err() != nil {
		c.wsMu.Unlock()
		ctx.AbortWithStatus(http.StatusServiceUnavailable)
		return
	}
	c.wsHandlers.Add(1)
	c.wsMu.Unlock()
	defer c.wsHandlers.Done()

	// Keep Gorilla's same-host Origin check. Never authenticate via the URL.
	upgrader := websocket.Upgrader{HandshakeTimeout: 5 * time.Second}
	conn, err := upgrader.Upgrade(ctx.Writer, ctx.Request, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetReadLimit(maxAccessFrame)
	// HTTP shutdown does not close hijacked connections.
	stop := context.AfterFunc(c.wsContext, func() { _ = conn.Close() })
	defer stop()
	for {
		if err := conn.SetReadDeadline(time.Now().Add(150 * time.Second)); err != nil {
			return
		}
		kind, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.TextMessage {
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseUnsupportedData, "text frames only"), time.Now().Add(5*time.Second))
			return
		}
		frame, failure := parseAccessFrame(raw)
		var response accessReply
		if failure != nil {
			response = *failure
		} else {
			response = c.executeFrame(c.wsContext, frame)
		}
		if conn.SetWriteDeadline(time.Now().Add(5*time.Second)) != nil || conn.WriteJSON(response) != nil {
			return
		}
	}
}
