// Command ws-node answers one simulated read_health query on the local server.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"nexus-core/examples/internal/healthquery"

	"github.com/gorilla/websocket"
)

func main() {
	node := flag.Uint("node-id", 0, "registered node ID")
	port := flag.Uint("port", 8080, "local nexus-core port")
	flag.Parse()
	if err := replyOnce(*node, *port, strings.TrimSpace(os.Getenv("NEXUS_NODE_TOKEN"))); err != nil {
		log.Fatal(err)
	}
}

func replyOnce(node, port uint, token string) error {
	if node == 0 || port == 0 || port > 65535 || !strings.HasPrefix(token, "node_") {
		return fmt.Errorf("provide a positive -node-id, a valid -port and NEXUS_NODE_TOKEN")
	}
	url := fmt.Sprintf("ws://127.0.0.1:%d/node-control/ws?node_id=%d", port, node)
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, _, err := dialer.Dial(url, http.Header{"Authorization": {"Bearer " + token}})
	if err != nil {
		return fmt.Errorf("handshake: %w", err)
	}
	defer conn.Close()
	conn.SetReadLimit(healthquery.MaxBytes)
	if err := conn.SetReadDeadline(time.Now().Add(time.Minute)); err != nil {
		return err
	}
	fmt.Printf("ready node_id=%d\n", node)
	kind, body, err := conn.ReadMessage()
	if err != nil {
		return fmt.Errorf("read command: %w", err)
	}
	cmd, ok := healthquery.Parse(body, node)
	if kind != websocket.TextMessage || !ok {
		return fmt.Errorf("expected a read_health command with 1..10 samples for node %d", node)
	}
	if err := conn.SetWriteDeadline(time.Now().Add(3 * time.Second)); err != nil {
		return err
	}
	reply := map[string]any{"command_id": cmd.ID, "status": "success", "result": map[string]bool{"ok": true}}
	if err := conn.WriteJSON(reply); err != nil {
		return fmt.Errorf("send receipt: %w", err)
	}
	fmt.Printf("replied command_id=%d samples=%d\n", cmd.ID, cmd.Payload["samples"])
	return nil
}
