// Command access-mqtt exercises native MQTT access through a trusted broker.
package main

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"nexus-core/examples/internal/accessclient"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	broker := flag.String("broker", "tcp://127.0.0.1:1883", "broker URL")
	prefix := flag.String("prefix", "nexus/access/v1", "server topic prefix")
	channel := flag.String("channel", "", "device channel allowed by the broker ACL")
	cfg, err := accessclient.Parse()
	if err != nil {
		return err
	}
	user, password := os.Getenv("NEXUS_MQTT_USERNAME"), os.Getenv("NEXUS_MQTT_PASSWORD")
	if user == "" || password == "" {
		return errors.New("set NEXUS_MQTT_USERNAME and NEXUS_MQTT_PASSWORD for this device")
	}
	u, err := url.Parse(*broker)
	if err != nil || u.Hostname() == "" || u.Port() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		!(u.Scheme == "ssl" || (u.Scheme == "tcp" && net.ParseIP(u.Hostname()).IsLoopback())) {
		return errors.New("expected ssl://host:port or tcp on a loopback IP without credentials or query")
	}
	if len(*prefix) > 256 {
		return errors.New("topic prefix exceeds 256 bytes")
	}
	segment := regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")
	for _, part := range append(strings.Split(*prefix, "/"), *channel) {
		if !segment.MatchString(part) {
			return errors.New("provide a valid -channel and -prefix")
		}
	}
	topic := *prefix + "/" + *channel

	lost := make(chan struct{})
	opts := mqtt.NewClientOptions().AddBroker(u.String()).SetClientID("access-" + rand.Text()).
		SetUsername(user).SetPassword(password).SetProtocolVersion(4).SetCleanSession(true).SetAutoReconnect(false).
		SetConnectTimeout(5 * time.Second).SetWriteTimeout(5 * time.Second).
		SetConnectionLostHandler(func(mqtt.Client, error) { close(lost) }).
		// Dial directly so an environment proxy cannot redirect loopback traffic.
		SetCustomOpenConnectionFn(func(*url.URL, mqtt.ClientOptions) (net.Conn, error) {
			d := &net.Dialer{Timeout: 5 * time.Second}
			if u.Scheme == "ssl" {
				return tls.DialWithDialer(d, "tcp", u.Host, &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12})
			}
			return d.Dial("tcp", u.Host)
		})
	client := mqtt.NewClient(opts)
	if t := client.Connect(); !t.WaitTimeout(6*time.Second) || t.Error() != nil {
		return errors.New("MQTT connection failed")
	}
	defer client.Disconnect(250)

	// Subscribe first. A PUBACK alone says nothing about the subscription license.
	response := topic + "/response"
	inbox := make(chan accessclient.Reply, 4)
	sub := client.Subscribe(response, 1, func(_ mqtt.Client, m mqtt.Message) {
		var r accessclient.Reply
		if m.Topic() != response || m.Qos() != 1 || m.Retained() || len(m.Payload()) > 64<<10 || json.Unmarshal(m.Payload(), &r) != nil {
			return
		}
		select {
		case inbox <- r:
		default: // Never block Paho. A missing response times out safely.
		}
	})
	if t, ok := sub.(*mqtt.SubscribeToken); !ok || !t.WaitTimeout(5*time.Second) || t.Error() != nil || t.Result()[response] != 1 {
		return errors.New("missing MQTT QoS 1 subscription confirmation")
	}
	return cfg.Run(func(req accessclient.Request) (accessclient.Reply, error) {
		data, err := json.Marshal(req)
		if err != nil {
			return accessclient.Reply{}, err
		}
		if t := client.Publish(topic+"/request", 1, false, data); !t.WaitTimeout(5*time.Second) || t.Error() != nil {
			return accessclient.Reply{}, errors.New("MQTT publish failed")
		}
		timeout := time.After(15 * time.Second)
		for {
			select {
			case <-lost:
				return accessclient.Reply{}, errors.New("broker disconnected")
			case <-timeout:
				return accessclient.Reply{}, errors.New("no matching access response within 15s")
			case r := <-inbox:
				if r.ID == req.ID {
					return r, nil
				}
			}
		}
	})
}
