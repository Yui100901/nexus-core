package secureclient

import (
	"bytes"
	"context"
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

// Recreate the protocol session on the next attempt, including MQTT
// subscription and credentials. Neither Paho nor the transports retry grants.
type connection struct {
	ctx                       context.Context
	endpoint, prefix, channel string
	exchange                  roundTrip
	disconnect                func()
}

func (c *connection) close() {
	if c.disconnect != nil {
		c.disconnect()
	}
	c.exchange, c.disconnect = nil, nil
}

func (c *connection) send(body []byte, id string) ([]byte, error) {
	if err := c.ctx.Err(); err != nil {
		return nil, err
	}
	if c.exchange == nil {
		var err error
		c.exchange, c.disconnect, err = connect(c.ctx, c.endpoint, c.prefix, c.channel)
		if err != nil {
			return nil, err
		}
	}
	reply, err := c.exchange(body, id)
	if err != nil {
		c.close()
	}
	return reply, err
}

func connect(ctx context.Context, endpoint, prefix, channel string) (roundTrip, func(), error) {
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
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
			if err != nil {
				return nil, errors.New("invalid HTTP endpoint")
			}
			req.Header.Set("Content-Type", "application/json")
			res, err := client.Do(req)
			if err != nil {
				return nil, transportError(err)
			}
			defer res.Body.Close()
			if res.StatusCode != http.StatusOK {
				return nil, httpFailure(res)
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
		conn, response, err := dialer.DialContext(ctx, u.String(), nil)
		if err != nil {
			if response != nil {
				response.Body.Close()
				return nil, nil, httpFailure(response)
			}
			return nil, nil, transportError(err)
		}
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		conn.SetReadLimit(secureaccess.MaxFrame)
		send := func(body []byte, _ string) ([]byte, error) {
			if conn.SetWriteDeadline(time.Now().Add(5*time.Second)) != nil || conn.SetReadDeadline(time.Now().Add(timeout)) != nil {
				return nil, errors.New("WebSocket send failed")
			}
			if err := conn.WriteMessage(websocket.TextMessage, body); err != nil {
				return nil, transportError(err)
			}
			kind, raw, err := conn.ReadMessage()
			if websocket.IsCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure, websocket.CloseNormalClosure, websocket.CloseServiceRestart) {
				return nil, &retry{cause: "WebSocket disconnected", network: true}
			}
			if err != nil {
				return nil, transportError(err)
			}
			if kind != websocket.TextMessage {
				return nil, errors.New("missing WebSocket text response")
			}
			return raw, nil
		}
		return send, func() { stop(); _ = conn.Close() }, nil
	case u.Port() != "" && u.Path == "" && (u.Scheme == "ssl" || (local && u.Scheme == "tcp")):
		return connectMQTT(ctx, u, config, prefix, channel)
	}
	return nil, nil, errors.New("expected HTTPS /access/secure, WSS /access/ws or ssl://host:port (plaintext only on loopback IP)")
}

func connectMQTT(ctx context.Context, u *url.URL, config *tls.Config, prefix, channel string) (roundTrip, func(), error) {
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
				return (&tls.Dialer{NetDialer: d, Config: config}).DialContext(ctx, "tcp", u.Host)
			}
			return d.DialContext(ctx, "tcp", u.Host)
		})
	client := mqtt.NewClient(opts)
	t := client.Connect()
	if !t.WaitTimeout(6 * time.Second) {
		client.Disconnect(0)
		return nil, nil, &retry{cause: "MQTT connect timeout", network: true}
	}
	if err := t.Error(); err != nil {
		return nil, nil, transportError(err)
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
	token, ok := sub.(*mqtt.SubscribeToken)
	if !ok {
		closeConn()
		return nil, nil, errors.New("invalid MQTT subscription token")
	}
	if err := subscription(ctx, token, base+"/response", lost, 5*time.Second); err != nil {
		closeConn()
		return nil, nil, err
	}
	send := func(body []byte, id string) ([]byte, error) {
		if t := client.Publish(base+"/request", 1, false, body); !t.WaitTimeout(5*time.Second) || t.Error() != nil {
			select {
			case <-lost:
				return nil, &retry{cause: "MQTT disconnected", network: true}
			default:
				return nil, &retry{cause: "MQTT publish failed"}
			}
		}
		deadline := time.After(timeout)
		for {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-lost:
				return nil, &retry{cause: "MQTT disconnected", network: true}
			case <-deadline:
				return nil, &retry{cause: "missing MQTT reply", network: true}
			case raw := <-inbox:
				var env secureaccess.Envelope
				if json.Unmarshal(raw, &env) != nil || env.RequestID == "" {
					return nil, errors.New("invalid MQTT response")
				}
				if env.RequestID == id {
					return raw, nil
				}
			}
		}
	}
	return send, closeConn, nil
}

type subAck interface {
	Done() <-chan struct{}
	Error() error
	Result() map[string]byte
}

func subscription(ctx context.Context, token subAck, topic string, lost <-chan struct{}, timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-lost:
		return &retry{cause: "MQTT disconnected", network: true}
	case <-timer.C:
		return &retry{cause: "MQTT subscription timeout", network: true}
	case <-token.Done():
		if err := token.Error(); err != nil {
			return transportError(err)
		}
		if token.Result()[topic] != 1 {
			return errors.New("MQTT subscription denied")
		}
		return nil
	}
}
