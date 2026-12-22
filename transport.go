package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"nexus-core/global"
)

// Only direct TLS may listen outside loopback. In proxy mode the local reverse
// proxy is part of the trust boundary and must overwrite X-Forwarded-Proto.
func newTransport(cfg *global.Config, app http.Handler) (*http.Server, error) {
	mode := os.Getenv("NEXUS_TRANSPORT")
	cert, key := os.Getenv("NEXUS_TLS_CERT_FILE"), os.Getenv("NEXUS_TLS_KEY_FILE")
	if cfg.Port < 1 || cfg.Port > 65535 {
		return nil, errors.New("invalid port")
	}
	s := &http.Server{Addr: fmt.Sprintf("127.0.0.1:%d", cfg.Port), Handler: app,
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	if mode != "tls" && (cert != "" || key != "") {
		return nil, errors.New("TLS files require NEXUS_TRANSPORT=tls")
	}
	switch mode {
	case "", "local":
		// A misconfigured production broker must never receive a password in clear.
	case "tls":
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return nil, errors.New("cannot load TLS certificate and private key")
		}
		s.TLSConfig = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
		s.Addr = fmt.Sprintf(":%d", cfg.Port)
	case "proxy":
		s.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			protos := r.Header.Values("X-Forwarded-Proto")
			if err != nil || !net.ParseIP(host).IsLoopback() || len(protos) != 1 || protos[0] != "https" {
				http.Error(w, "trusted HTTPS proxy required", http.StatusForbidden)
				return
			}
			app.ServeHTTP(w, r)
		})
	default:
		return nil, errors.New("NEXUS_TRANSPORT must be local, proxy or tls")
	}
	local := mode == "" || mode == "local"
	if cfg.MQTTAccess.Enabled && !validBroker(cfg.MQTTAccess.BrokerURL, local) {
		return nil, errors.New("mqtt_access requires ssl://host:port (loopback tcp only in local mode)")
	}
	if cfg.MQTT.BrokerURL != "" && !validBroker(cfg.MQTT.BrokerURL, local) {
		return nil, errors.New("mqtt requires ssl://host:port (loopback tcp only in local mode)")
	}
	return s, nil
}

func validBroker(raw string, local bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Hostname() == "" || u.Path != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || strings.Contains(raw, "#") {
		return false
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port == 0 {
		return false
	}
	return u.Scheme == "ssl" || (local && u.Scheme == "tcp" && net.ParseIP(u.Hostname()).IsLoopback())
}

func serve(server *http.Server, listener net.Listener) error {
	if server.TLSConfig != nil {
		return server.ServeTLS(listener, "", "")
	}
	return server.Serve(listener)
}
