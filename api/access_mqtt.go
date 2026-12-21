package api

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"

	"nexus-core/domain/service"
	"nexus-core/global"
)

const (
	mqttAccessTimeout = 5 * time.Second
	mqttRequestLimit  = 32768
)

func validateMQTTAccess(cfg *global.MQTTAccessConfig) error {
	if cfg.ClientID == "" {
		cfg.ClientID = "nexus-core-access"
	}
	if cfg.TopicPrefix == "" {
		cfg.TopicPrefix = "nexus/access/v1"
	}
	if password, ok := os.LookupEnv("NEXUS_MQTT_ACCESS_PASSWORD"); ok {
		cfg.Password = password
	}
	if !accessID.MatchString(cfg.ClientID) || strings.TrimSpace(cfg.Username) == "" || cfg.Password == "" {
		return errors.New("mqtt_access requires a valid client_id, username and password")
	}
	if len(cfg.TopicPrefix) > 256 {
		return errors.New("mqtt_access.topic_prefix is too long")
	}
	for _, part := range strings.Split(cfg.TopicPrefix, "/") {
		if !accessID.MatchString(part) {
			return errors.New("invalid mqtt_access.topic_prefix segment")
		}
	}
	u, err := url.Parse(cfg.BrokerURL)
	if err != nil || u.User != nil || u.Hostname() == "" || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return errors.New("mqtt_access.broker_url must contain only scheme, host and port")
	}
	if p, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || p == 0 {
		return errors.New("invalid mqtt_access.broker_url port")
	}
	if u.Scheme != "ssl" && !(u.Scheme == "tcp" && net.ParseIP(u.Hostname()).IsLoopback()) {
		return errors.New("mqtt_access requires ssl:// or tcp:// with a loopback IP")
	}
	return nil
}

// StartMQTTAccess runs a clean subscription independently of remote control.
// A broker outage must not prevent HTTP and WebSocket clients from connecting.
func (c *AccessController) StartMQTTAccess(ctx context.Context, cfg global.MQTTAccessConfig) (<-chan struct{}, error) {
	done := make(chan struct{})
	if !cfg.Enabled {
		close(done)
		return done, nil
	}
	if err := validateMQTTAccess(&cfg); err != nil {
		return nil, err
	}
	go func() {
		defer close(done)
		recent := mqttRecent{expires: make(map[string]time.Time)}
		delay := time.Second
		for ctx.Err() == nil {
			if c.mqttSession(ctx, cfg, &recent) {
				delay = time.Second
			}
			if ctx.Err() != nil {
				return
			}
			log.Printf("MQTT access disconnected, retrying in %s", delay)
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
				delay = min(2*delay, 15*time.Second)
			}
		}
	}()
	return done, nil
}

// Only the session loop touches this bounded FIFO, including after reconnect.
// Never keep the payload, tokens or a prior positive authorization response.
type mqttRecent struct {
	expires map[string]time.Time
	queue   []string
}

func (r *mqttRecent) duplicate(channel, id string, now time.Time) bool {
	key := channel + "/" + id
	if r.expires[key].After(now) {
		return true
	}
	for len(r.queue) != 0 && (len(r.queue) >= mqttRequestLimit || !r.expires[r.queue[0]].After(now)) {
		delete(r.expires, r.queue[0])
		r.queue[0] = ""
		r.queue = r.queue[1:]
	}
	r.expires[key] = now.Add(time.Minute)
	r.queue = append(r.queue, key)
	return false
}

func mqttAccessChannel(prefix string, msg paho.Message) string {
	if msg.Qos() != 1 || msg.Retained() || len(msg.Payload()) > maxAccessFrame {
		return ""
	}
	channel, ok := strings.CutPrefix(msg.Topic(), prefix+"/")
	if !ok {
		return ""
	}
	channel, ok = strings.CutSuffix(channel, "/request")
	if !ok || !accessID.MatchString(channel) {
		return ""
	}
	return channel
}

func mqttAccessOK(ctx context.Context, t paho.Token) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(mqttAccessTimeout):
		return false
	case <-t.Done():
		return t.Error() == nil
	}
}

// Each reconnect gets a fresh Paho client. No async retries may outlive the
// application or publish a previous session's queued successful replies.
func (c *AccessController) mqttSession(parent context.Context, cfg global.MQTTAccessConfig, recent *mqttRecent) bool {
	ctx, cancel := context.WithCancel(parent)
	var stopHandshakeWatch func() bool
	opts := paho.NewClientOptions().AddBroker(cfg.BrokerURL).
		SetClientID(cfg.ClientID).SetUsername(cfg.Username).SetPassword(cfg.Password).
		SetProtocolVersion(4).SetCleanSession(true).SetAutoReconnect(false).SetConnectRetry(false).
		SetOrderMatters(true).SetConnectTimeout(mqttAccessTimeout).SetWriteTimeout(mqttAccessTimeout).
		SetKeepAlive(15 * time.Second).SetPingTimeout(mqttAccessTimeout).
		SetConnectionLostHandler(func(paho.Client, error) { cancel() }).
		SetCustomOpenConnectionFn(func(u *url.URL, _ paho.ClientOptions) (net.Conn, error) {
			// Dial directly, including for loopback addresses on hosts with a proxy.
			d := &net.Dialer{Timeout: mqttAccessTimeout}
			dial := d.DialContext
			if u.Scheme == "ssl" {
				secure := &tls.Dialer{NetDialer: d, Config: &tls.Config{MinVersion: tls.VersionTLS12}}
				dial = secure.DialContext
			}
			conn, err := dial(ctx, "tcp", u.Host)
			if err == nil {
				// Paho cannot disconnect until the broker sends CONNACK.
				stopHandshakeWatch = context.AfterFunc(ctx, func() { _ = conn.Close() })
			}
			return conn, err
		})
	client := paho.NewClient(opts)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer client.Disconnect(250)
	defer cancel()
	if !mqttAccessOK(ctx, client.Connect()) {
		return false
	}
	stopHandshakeWatch()

	type request struct {
		channel string
		payload []byte
	}
	inbox := make(chan request, 128)
	filter := cfg.TopicPrefix + "/+/request"
	sub := client.Subscribe(filter, 1, func(_ paho.Client, msg paho.Message) {
		channel := mqttAccessChannel(cfg.TopicPrefix, msg)
		if channel == "" {
			return
		}
		// The ordered Paho callback must never wait for a worker or a PUBACK.
		// A transport ACK is not a business response. A full inbox times out.
		select {
		case inbox <- request{channel, msg.Payload()}:
		default:
		}
	})
	if !mqttAccessOK(ctx, sub) || sub.(*paho.SubscribeToken).Result()[filter] != 1 {
		return false
	}
	log.Print("MQTT access subscribed")
	publish := func(topic string, reply accessReply) {
		if ctx.Err() != nil {
			return
		}
		payload, err := json.Marshal(reply)
		if err != nil || !mqttAccessOK(ctx, client.Publish(topic, 1, false, payload)) {
			cancel()
		}
	}
	// Do not stall dispatch on PUBACK for a malformed or overloaded request.
	// If even the rejection path is saturated, the client must time out.
	rejections := make(chan struct{}, 8)
	reject := func(topic string, reply accessReply) {
		select {
		case rejections <- struct{}{}:
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer func() { <-rejections }()
				publish(topic, reply)
			}()
		default:
		}
	}
	// Bound even the work outside the shared HTTP/WS/MQTT database gate.
	slots := make(chan struct{}, 64)
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case req := <-inbox:
			topic := cfg.TopicPrefix + "/" + req.channel + "/response"
			frame, failure := parseAccessFrame(req.payload)
			if failure != nil {
				reject(topic, *failure)
				continue
			}
			if recent.duplicate(req.channel, frame.RequestID, time.Now()) {
				continue
			}
			select {
			case slots <- struct{}{}:
				workers.Add(1)
				go func() {
					defer workers.Done()
					defer func() { <-slots }()
					publish(topic, c.executeMQTTFrame(ctx, frame))
				}()
			default:
				c.gate.stats.rejected.Add(1)
				reject(topic, frame.reply(accessOverloaded()))
			}
		}
	}
	return true
}

// MQTT handlers run outside Gin's recovery middleware. Never log panic data.
func (c *AccessController) executeMQTTFrame(ctx context.Context, f accessFrame) (reply accessReply) {
	defer func() {
		if recover() != nil {
			reply = f.failure(service.ErrInternal("internal server error"))
		}
	}()
	return c.executeFrame(ctx, f)
}
