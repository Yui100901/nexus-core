// Command mqtt-node runs a single read_health exercise on the local machine.
// The caller registers the node and maintains its normal license heartbeat.
package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"nexus-core/examples/internal/healthquery"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

type response struct {
	Code int `json:"code"`
	Data struct {
		ID       uint   `json:"id"`
		NodeID   uint   `json:"node_id"`
		Service  string `json:"service_identifier"`
		Status   int    `json:"status"`
		Protocol string `json:"protocol"`
		Endpoint string `json:"endpoint"`
		Result   struct {
			Healthy bool `json:"healthy"`
		} `json:"result"`
	} `json:"data"`
}

func post(address, token, body string) (response, error) {
	var out response
	req, err := http.NewRequest(http.MethodPost, address, strings.NewReader(body))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	client := http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := client.Do(req)
	if err != nil {
		return out, errors.New("node API request failed")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return out, fmt.Errorf("node API returned HTTP %d", res.StatusCode)
	}
	if json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&out) != nil || out.Code != http.StatusOK {
		return out, errors.New("invalid node API response")
	}
	return out, nil
}

func run() error {
	node := flag.Uint("node-id", 0, "registered node ID")
	serverPort := flag.Int("server-port", 8080, "local API port")
	brokerPort := flag.Int("broker-port", 1883, "local MQTT port")
	flag.Parse()
	if *node == 0 || *serverPort < 1 || *serverPort > 65535 || *brokerPort < 1 || *brokerPort > 65535 || flag.NArg() != 0 {
		return errors.New("provide a positive -node-id and valid local ports")
	}
	token := os.Getenv("NEXUS_NODE_TOKEN")
	user, password := os.Getenv("NEXUS_MQTT_USERNAME"), os.Getenv("NEXUS_MQTT_PASSWORD")
	if !strings.HasPrefix(token, "node_") || user == "" || password == "" {
		return errors.New("set NEXUS_NODE_TOKEN, NEXUS_MQTT_USERNAME and NEXUS_MQTT_PASSWORD")
	}

	base := fmt.Sprintf("http://127.0.0.1:%d", *serverPort)
	broker := fmt.Sprintf("127.0.0.1:%d", *brokerPort)
	topic := fmt.Sprintf("nodes/%d/control/%s", *node, healthquery.Service)
	lost := make(chan struct{})
	options := mqtt.NewClientOptions().AddBroker("tcp://" + broker).
		SetClientID("exercise-" + rand.Text()).SetUsername(user).SetPassword(password).
		SetConnectTimeout(5 * time.Second).SetAutoReconnect(false).
		SetConnectionLostHandler(func(mqtt.Client, error) { close(lost) }).
		// Paho's default TCP dialer may honor an environment proxy.
		SetCustomOpenConnectionFn(func(*url.URL, mqtt.ClientOptions) (net.Conn, error) {
			return net.DialTimeout("tcp4", broker, 5*time.Second)
		})
	client := mqtt.NewClient(options)
	if t := client.Connect(); !t.WaitTimeout(6*time.Second) || t.Error() != nil {
		return errors.New("local MQTT connection failed")
	}
	defer client.Disconnect(250)

	inbox := make(chan healthquery.Command, 1)
	sub := client.Subscribe(topic, 1, func(_ mqtt.Client, m mqtt.Message) {
		if m.Topic() != topic || m.Qos() != 1 || m.Retained() {
			return
		}
		if c, ok := healthquery.Parse(m.Payload(), *node); ok {
			select {
			case inbox <- c:
			default: // Never block Paho while the first command is handled.
			}
		}
	})
	if ack, ok := sub.(*mqtt.SubscribeToken); !ok || !ack.WaitTimeout(5*time.Second) || ack.Error() != nil || ack.Result()[topic] != 1 {
		return errors.New("missing MQTT QoS 1 subscription confirmation")
	}

	body := fmt.Sprintf(`{"node_id":%d,"service_identifier":%q,"protocol":"mqtt","endpoint":%q,
		"schema":{"fields":{"samples":{"source":"sample_count","type":"integer","default":1,"minimum":1,"maximum":10}}}}`, *node, healthquery.Service, topic)
	report, err := post(base+"/node-capabilities", token, body)
	if err != nil {
		return fmt.Errorf("report capability: %w", err)
	}
	if d := report.Data; d.NodeID != *node || d.Service != healthquery.Service || d.Protocol != "mqtt" || d.Endpoint != topic || d.Status != 1 {
		return errors.New("unexpected capability confirmation")
	}
	fmt.Printf("ready topic=%s qos=1\n", topic)

	select {
	case <-lost:
		return errors.New("broker disconnected")
	case <-time.After(120 * time.Second):
		return errors.New("no valid read_health command within 120s")
	case c := <-inbox:
		// Simulate a healthy node without executing any code from the payload.
		path := fmt.Sprintf("/control-commands/%d/complete", c.ID)
		ack, err := post(base+path, token, `{"status":"success","result":{"ok":true}}`)
		if err != nil {
			return fmt.Errorf("receipt for command_id=%d: %w", c.ID, err)
		}
		if d := ack.Data; d.ID != c.ID || d.NodeID != *node || d.Service != healthquery.Service || d.Status != 3 || !d.Result.Healthy {
			return fmt.Errorf("unexpected receipt for command_id=%d", c.ID)
		}
		fmt.Printf("completed command_id=%d samples=%d healthy=true\n", c.ID, c.Payload["samples"])
		return nil
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
