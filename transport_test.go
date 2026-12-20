package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nexus-core/global"
)

func TestTransportBoundaries(t *testing.T) {
	t.Setenv("NEXUS_TRANSPORT", "")
	t.Setenv("NEXUS_TLS_CERT_FILE", "")
	t.Setenv("NEXUS_TLS_KEY_FILE", "")
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	cfg := &global.Config{Port: 8080}
	s, err := newTransport(cfg, app)
	if err != nil || s.Addr != "127.0.0.1:8080" {
		t.Fatal("default must stay on loopback")
	}
	for _, mode := range []string{"unknown", "tls"} {
		t.Setenv("NEXUS_TRANSPORT", mode)
		if _, err := newTransport(cfg, app); err == nil {
			t.Fatalf("accepted incomplete %s", mode)
		}
	}
	t.Setenv("NEXUS_TRANSPORT", "proxy")
	s, err = newTransport(cfg, app)
	if err != nil || s.Addr != "127.0.0.1:8080" {
		t.Fatal("proxy must bind loopback")
	}
	for _, tc := range []struct {
		ip      string
		headers []string
		status  int
	}{
		{"127.0.0.1", []string{"https"}, 204}, {"127.0.0.1", nil, 403}, {"127.0.0.1", []string{"https", "http"}, 403},
		{"127.0.0.1", []string{"http"}, 403}, {"192.0.2.33", []string{"https"}, 403},
	} {
		r := httptest.NewRequest("GET", "/access/ws", nil)
		r.RemoteAddr = tc.ip + ":1234"
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		for _, v := range tc.headers {
			r.Header.Add("X-Forwarded-Proto", v)
		}
		w := httptest.NewRecorder()
		s.Handler.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatal("incorrect proxy admission", tc)
		}
	}
	cfg.MQTTAccess.Enabled = true
	for _, broker := range []string{"tcp://127.0.0.1:1883", "ssl://broker:0", "ssl://device:secret@broker:8883", "tcp://remote:1883"} {
		cfg.MQTTAccess.BrokerURL = broker
		if _, err := newTransport(cfg, app); err == nil || strings.Contains(err.Error(), "secret") {
			t.Fatal("invalid broker handling")
		}
	}
	cfg.MQTTAccess.BrokerURL = "ssl://broker:8883"
	cfg.MQTT.BrokerURL = "tcp://127.0.0.1:1883"
	if _, err := newTransport(cfg, app); err == nil {
		t.Fatal("control broker must use TLS")
	}
	cfg.MQTT.BrokerURL = ""
	if _, err := newTransport(cfg, app); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NEXUS_TRANSPORT", "tls")
	dir := t.TempDir()
	for name, kind := range map[string]string{"NEXUS_TLS_CERT_FILE": "cert", "NEXUS_TLS_KEY_FILE": "key"} {
		path := filepath.Join(dir, kind)
		if err := os.WriteFile(path, []byte("bad"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(name, path)
	}
	if _, err := newTransport(cfg, app); err == nil {
		t.Fatal("accepted broken TLS pair")
	}
}

func TestDirectTLS(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer ts.Close()
	cert := ts.TLS.Certificates[0]
	dir := t.TempDir()
	pk, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, typ string, data []byte) {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: data}), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(name, path)
	}
	write("NEXUS_TLS_CERT_FILE", "CERTIFICATE", cert.Certificate[0])
	write("NEXUS_TLS_KEY_FILE", "PRIVATE KEY", pk)
	t.Setenv("NEXUS_TRANSPORT", "tls")
	s, err := newTransport(&global.Config{Port: 8443}, http.NotFoundHandler())
	if err != nil || s.Addr != ":8443" || s.TLSConfig.MinVersion < tls.VersionTLS12 || len(s.TLSConfig.Certificates) != 1 {
		t.Fatal("invalid secure listener")
	}
}
