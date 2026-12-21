package api

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"nexus-core/global"
	"nexus-core/secureclient"
)

func testSecureClientBrokerRestart(t *testing.T) {
	b := prepareMosquitto(t)
	topic := b.prefix + "/alpha"
	acl := fmt.Sprintf("user publisher\ntopic read %[1]s/request\ntopic write %[1]s/response\nuser alpha\ntopic write %[1]s/request\ntopic read %[1]s/response\n", topic)
	if err := os.WriteFile(filepath.Join(b.dir, "acl"), []byte(acl), 0600); err != nil {
		t.Fatal(err)
	}
	stop := b.start(t)
	s, controller := secureScenario(t)
	t.Setenv("NEXUS_MQTT_USERNAME", "alpha")
	t.Setenv("NEXUS_MQTT_PASSWORD", b.passwords["alpha"])
	t.Setenv("NEXUS_MQTT_ACCESS_PASSWORD", b.passwords["publisher"])
	t.Setenv("NEXUS_TPM_HANDLE", "")
	os.Unsetenv("NEXUS_TPM_HANDLE")
	t.Setenv("NEXUS_DEVICE_ATTESTATION_FILE", "")
	ctx, cancel := context.WithTimeout(b.ctx, 26*time.Second)
	defer cancel()
	url := "tcp://" + b.addr
	done, err := controller.StartMQTTAccess(ctx, global.MQTTAccessConfig{Enabled: true, BrokerURL: url, Username: "publisher", TopicPrefix: b.prefix})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("access listener did not stop")
		}
	}()
	// Wait for the server's asynchronous subscription with a non-mutating
	// probe. Do not repeat enrollment if its response is lost.
	ready := func() {
		c, inbox := subscribeMQTTNode(t, url, "alpha", b.passwords["alpha"], topic+"/response")
		defer c.Disconnect(100)
		for i := range 40 {
			msg := fmt.Sprintf(`{"request_id":"probe-%d","op":"heartbeat","data":{}}`, i)
			tok := c.Publish(topic+"/request", 1, false, msg)
			if !tok.WaitTimeout(time.Second) || tok.Error() != nil {
				t.Fatal("probe failed")
			}
			select {
			case <-inbox:
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
		t.Fatal("access listener unavailable")
	}
	ready()
	opts := secureclient.Options{URL: url, MQTTChannel: "alpha", MQTTPrefix: b.prefix, Version: "1.0.0",
		Profile: secureProfile(t, s, "enable"), StateDir: filepath.Join(t.TempDir(), "device"), LicenseKey: s.licenseKey}
	if err := secureclient.Once(ctx, opts, "register", true, func(st secureclient.Status) {
		if !st.Active() {
			t.Fatal("did not enroll")
		}
	}); err != nil {
		t.Fatal(err)
	}
	// Shorten only the local test interval and mark the saved session due
	// for rotation so that Run performs a real signed resume + heartbeat.
	path := filepath.Join(opts.StateDir, "session.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err = json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	state["heartbeat_interval"] = 1
	state["session_expires_at"] = time.Now().Add(-time.Minute).UTC()
	raw, err = json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	opts.LicenseKey = ""
	count := 0
	paused := false
	err = secureclient.Run(ctx, opts, func(st secureclient.Status) {
		if !st.Active() {
			if count == 1 {
				paused = true
			}
			return
		}
		count++
		if st.Offline || st.LicenseID != s.licenseID || st.ProductID != s.productID {
			t.Fatal("unexpected identity or offline authority")
		}
		switch count {
		case 1:
			stop()
			b.start(t)
			ready()
		case 2:
			if !paused {
				t.Fatal("client stayed enabled after disconnect")
			}
			doJSON(t, s.router, "POST", "/licenses/"+uintString(s.licenseID)+"/force-offline", nil)
		default:
			t.Fatal("client kept using a forced-offline session")
		}
	})
	if count != 2 || err == nil || ctx.Err() != nil {
		t.Fatalf("confirmations %d, terminal error %v", count, err)
	}
}
