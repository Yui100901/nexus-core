package main

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"nexus-core/secureaccess"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/gorilla/websocket"
)

const timeout = 15 * time.Second

type roundTrip func(raw []byte, requestID string) ([]byte, error)

func connect(endpoint, prefix, channel string) (roundTrip, func(), error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return nil, nil, errors.New("expected an endpoint without credentials, query or fragment")
	}
	local := net.ParseIP(u.Hostname()).IsLoopback()
	config := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: u.Hostname()}
	switch {
	case u.Path == "/access/secure" && (u.Scheme == "https" || (local && u.Scheme == "http")):
		client := &http.Client{Timeout: timeout, Transport: &http.Transport{TLSClientConfig: config},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		send := func(body []byte, _ string) ([]byte, error) {
			res, err := client.Post(u.String(), "application/json", bytes.NewReader(body))
			if err != nil {
				return nil, errors.New("access request failed")
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK {
				return nil, errors.New("expected HTTP 200 with a signed response")
			}
			// Business failures are inside the signed envelope.
			raw, err := io.ReadAll(io.LimitReader(res.Body, secureaccess.MaxFrame+1))
			if err != nil || len(raw) > secureaccess.MaxFrame {
				return nil, errors.New("invalid response length")
			}
			return raw, nil
		}
		return send, client.CloseIdleConnections, nil
	case u.Path == "/access/ws" && (u.Scheme == "wss" || (local && u.Scheme == "ws")):
		dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second, TLSClientConfig: config}
		conn, _, err := dialer.Dial(u.String(), nil)
		if err != nil {
			return nil, nil, errors.New("WebSocket handshake failed")
		}
		conn.SetReadLimit(secureaccess.MaxFrame)
		send := func(body []byte, _ string) ([]byte, error) {
			if conn.SetWriteDeadline(time.Now().Add(5*time.Second)) != nil || conn.WriteMessage(websocket.TextMessage, body) != nil ||
				conn.SetReadDeadline(time.Now().Add(timeout)) != nil {
				return nil, errors.New("WebSocket send failed")
			}
			kind, raw, err := conn.ReadMessage()
			if err != nil || kind != websocket.TextMessage {
				return nil, errors.New("missing WebSocket text response")
			}
			return raw, nil
		}
		return send, func() { _ = conn.Close() }, nil
	case u.Port() != "" && u.Path == "" && (u.Scheme == "ssl" || (local && u.Scheme == "tcp")):
		return connectMQTT(u, config, prefix, channel)
	}
	return nil, nil, errors.New("expected HTTPS /access/secure, WSS /access/ws or ssl://host:port (plaintext only on loopback IP)")
}

func connectMQTT(u *url.URL, config *tls.Config, prefix, channel string) (roundTrip, func(), error) {
	segment := regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")
	if len(prefix) > 256 || !segment.MatchString(channel) {
		return nil, nil, errors.New("invalid MQTT channel or topic prefix")
	}
	for _, p := range strings.Split(prefix, "/") {
		if !segment.MatchString(p) {
			return nil, nil, errors.New("invalid MQTT prefix segment")
		}
	}
	user, password := os.Getenv("NEXUS_MQTT_USERNAME"), os.Getenv("NEXUS_MQTT_PASSWORD")
	if user == "" || password == "" {
		return nil, nil, errors.New("provide device MQTT credentials")
	}
	lost := make(chan struct{})
	opts := mqtt.NewClientOptions().AddBroker(u.String()).SetClientID("secure-" + rand.Text()).
		SetUsername(user).SetPassword(password).SetCleanSession(true).SetAutoReconnect(false).
		SetConnectTimeout(5 * time.Second).SetWriteTimeout(5 * time.Second).SetProtocolVersion(4).
		SetConnectionLostHandler(func(mqtt.Client, error) { close(lost) }).
		SetCustomOpenConnectionFn(func(*url.URL, mqtt.ClientOptions) (net.Conn, error) {
			d := &net.Dialer{Timeout: 5 * time.Second}
			if u.Scheme == "ssl" {
				return tls.DialWithDialer(d, "tcp", u.Host, config)
			}
			return d.Dial("tcp", u.Host)
		})
	client := mqtt.NewClient(opts)
	if t := client.Connect(); !t.WaitTimeout(6*time.Second) || t.Error() != nil {
		return nil, nil, errors.New("MQTT connection failed")
	}
	closeConn := func() { client.Disconnect(250) }
	base := prefix + "/" + channel
	inbox := make(chan []byte, 4)
	sub := client.Subscribe(base+"/response", 1, func(_ mqtt.Client, m mqtt.Message) {
		if m.Topic() != base+"/response" || m.Qos() != 1 || m.Retained() || len(m.Payload()) > secureaccess.MaxFrame {
			return
		}
		select {
		case inbox <- bytes.Clone(m.Payload()):
		default:
		}
	})
	if t, ok := sub.(*mqtt.SubscribeToken); !ok || !t.WaitTimeout(5*time.Second) || t.Error() != nil || t.Result()[base+"/response"] != 1 {
		closeConn()
		return nil, nil, errors.New("MQTT subscription denied")
	}
	send := func(body []byte, id string) ([]byte, error) {
		if t := client.Publish(base+"/request", 1, false, body); !t.WaitTimeout(5*time.Second) || t.Error() != nil {
			return nil, errors.New("MQTT publish failed")
		}
		deadline := time.After(timeout)
		for {
			select {
			case <-lost:
				return nil, errors.New("MQTT disconnected")
			case <-deadline:
				return nil, errors.New("missing MQTT reply")
			case raw := <-inbox:
				var env secureaccess.Envelope
				if json.Unmarshal(raw, &env) == nil && env.RequestID == id {
					return raw, nil
				}
			}
		}
	}
	return send, closeConn, nil
}
