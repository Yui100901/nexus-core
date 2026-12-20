// Command access-ws exercises the native access WebSocket, without REST calls.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net"
	"net/url"
	"time"

	"nexus-core/examples/internal/accessclient"

	"github.com/gorilla/websocket"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	address := flag.String("url", "ws://127.0.0.1:8080/access/ws", "access WebSocket URL")
	cfg, err := accessclient.Parse()
	if err != nil {
		return err
	}
	u, err := url.Parse(*address)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Path != "/access/ws" ||
		!(u.Scheme == "wss" || (u.Scheme == "ws" && net.ParseIP(u.Hostname()).IsLoopback())) {
		return errors.New("expected wss://host/access/ws or ws on a loopback IP without credentials or query")
	}
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, _, err := dialer.Dial(u.String(), nil)
	if err != nil {
		return errors.New("access WebSocket handshake failed")
	}
	defer conn.Close()
	conn.SetReadLimit(64 << 10)
	return cfg.Run(func(req accessclient.Request) (accessclient.Reply, error) {
		var reply accessclient.Reply
		if conn.SetWriteDeadline(time.Now().Add(5*time.Second)) != nil || conn.WriteJSON(req) != nil {
			return reply, errors.New("could not send access frame")
		}
		if err := conn.SetReadDeadline(time.Now().Add(15 * time.Second)); err != nil {
			return reply, err
		}
		kind, body, err := conn.ReadMessage()
		if err != nil || kind != websocket.TextMessage || json.Unmarshal(body, &reply) != nil {
			return reply, errors.New("missing or invalid access response")
		}
		return reply, nil
	})
}
