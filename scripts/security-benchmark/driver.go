// The benchmark runs exclusively against isolated loopback fixtures started by run.py.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/gorilla/websocket"
)

type Map = map[string]any
type config struct {
	Devices, Workers, SteadyRounds, MixedRounds, Clock, ServerPID int
	ServicePort, GatewayPort, BrokerPort                          int
	Secure, Compact                                               bool
	Shard, Shards                                                 int
	Admin                                                         string
	Passwords                                                     map[string]string
}

var cfg config
var httpClient *http.Client
var tlsConfig = &tls.Config{MinVersion: tls.VersionTLS13, MaxVersion: tls.VersionTLS13}

func local(port int) string { return "127.0.0.1:" + strconv.Itoa(port) }
func main() {
	log.SetFlags(0)
	raw, err := os.ReadFile("setup.json")
	check(err)
	check(json.Unmarshal(raw, &cfg))
	if len(os.Args) == 2 && os.Args[1] == "proxy" {
		proxy()
		return
	}
	transport := &http.Transport{MaxIdleConns: cfg.Workers + 10, MaxIdleConnsPerHost: cfg.Workers + 10, MaxConnsPerHost: cfg.Workers + 10, TLSClientConfig: tlsConfig, Proxy: nil}
	httpClient = &http.Client{Transport: transport, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if len(os.Args) == 2 && os.Args[1] == "capacity" {
		runCapacity()
		return
	}
	run()
}
func proxy() {
	dest, err := url.Parse("http://" + local(cfg.ServicePort))
	check(err)
	proxy := httputil.NewSingleHostReverseProxy(dest)
	proxy.Transport = &http.Transport{MaxIdleConns: cfg.Workers + 10, MaxIdleConnsPerHost: cfg.Workers + 10, Proxy: nil}
	serve := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("Forwarded")
		r.Header.Del("X-Forwarded-For")
		r.Header.Set("X-Forwarded-Proto", "https")
		proxy.ServeHTTP(w, r)
	})
	s := http.Server{Addr: local(cfg.GatewayPort), Handler: serve, TLSConfig: tlsConfig, ReadHeaderTimeout: 8 * time.Second}
	check(s.ListenAndServeTLS("cert.pem", "key.pem"))
}
func check(err error) {
	if err != nil {
		log.Fatalf("fixture aborted: %v", err)
	}
}
func encode(obj any) []byte { b, err := json.Marshal(obj); check(err); return b }
func call(path string, payload []byte, bearer string) ([]byte, error) {
	method := "POST"
	if len(payload) == 0 {
		method = "GET"
	}
	req, err := http.NewRequest(method, "https://"+local(cfg.GatewayPort)+path, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, errors.New("https transport failed")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, errors.New("https read failed")
	}
	return b, nil
}

type envelope struct {
	Code   int             `json:"code"`
	Reason string          `json:"reason"`
	Op     string          `json:"op"`
	ID     string          `json:"request_id"`
	Data   json.RawMessage `json:"data"`
}

func decode(raw []byte, id, op string) (json.RawMessage, error) {
	var e envelope
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, errors.New("invalid envelope")
	}
	if e.Code != 200 {
		return nil, fmt.Errorf("status_%d_%s", e.Code, e.Reason)
	}
	if id != "" && (e.Op != op || e.ID != id) {
		return nil, errors.New("correlation failed")
	}
	return e.Data, nil
}
func admin(path string, body any) json.RawMessage {
	var payload []byte
	if body != nil {
		payload = encode(body)
	}
	r, err := call(path, payload, cfg.Admin)
	check(err)
	data, err := decode(r, "", "")
	check(err)
	return data
}

type grant struct {
	ID  uint   `json:"id"`
	Key string `json:"license_key"`
}
type reply struct {
	SessionExpires time.Time `json:"session_expires_at"`
	Interval       int       `json:"heartbeat_interval"`
	ProductID      uint      `json:"product_id"`
	LicenseID      uint      `json:"license_id"`
	NodeID         uint      `json:"node_id"`
	Session        string    `json:"session_token"`
	Online         bool      `json:"online"`
	Mask           string    `json:"feature_mask"`
	Expiry         time.Time `json:"expired_at"`
	Bound          bool      `json:"binding_established"`
}
type device struct {
	index                      int
	name, protocol, session    string
	grant                      grant
	node                       uint
	ws                         *websocket.Conn
	broker                     mqtt.Client
	inbox                      chan []byte
	secure                     *secureDevice
	sent, received             int
	lastResponse, sessionUntil time.Time
}

func (d *device) open() error {
	switch d.protocol {
	case "wss":
		dialer := websocket.Dialer{TLSClientConfig: tlsConfig, HandshakeTimeout: 10 * time.Second}
		ws, _, err := dialer.Dial("wss://"+local(cfg.GatewayPort)+"/access/ws", nil)
		if err != nil {
			return errors.New("wss dial failed")
		}
		d.ws = ws
	case "mqtts":
		// Replies from an old subscription must never enter a new connection.
		inbox := make(chan []byte, 8)
		d.inbox = inbox
		opt := mqtt.NewClientOptions().AddBroker("ssl://" + local(cfg.BrokerPort)).SetUsername(d.name).SetPassword(cfg.Passwords[d.name]).SetProtocolVersion(4).SetClientID("bench-" + d.name).SetCleanSession(true).SetAutoReconnect(false).SetOrderMatters(true).SetWriteTimeout(6 * time.Second).SetConnectTimeout(8 * time.Second)
		opt.SetCustomOpenConnectionFn(func(u *url.URL, _ mqtt.ClientOptions) (net.Conn, error) {
			td := tls.Dialer{NetDialer: &net.Dialer{Timeout: 6 * time.Second}, Config: tlsConfig}
			return td.DialContext(context.Background(), "tcp", u.Host)
		})
		d.broker = mqtt.NewClient(opt)
		tok := d.broker.Connect()
		if !tok.WaitTimeout(9*time.Second) || tok.Error() != nil {
			return errors.New("mqtt dial failed")
		}
		topic := "nexus/access/v1/" + d.name + "/response"
		tok = d.broker.Subscribe(topic, 1, func(_ mqtt.Client, m mqtt.Message) {
			if m.Qos() == 1 && !m.Retained() && m.Topic() == topic {
				select {
				case inbox <- m.Payload():
				default:
				}
			}
		})
		if !tok.WaitTimeout(8*time.Second) || tok.Error() != nil || tok.(*mqtt.SubscribeToken).Result()[topic] != 1 {
			return errors.New("mqtt subscribe failed")
		}
	case "https":
		raw, err := call("/health", nil, "")
		if err != nil {
			return err
		}
		_, err = decode(raw, "", "")
		return err
	}
	return nil
}
func (d *device) close() {
	if d.ws != nil {
		d.ws.Close()
	}
	if d.broker != nil {
		d.broker.Disconnect(50)
	}
}
func (d *device) exchange(path string, b []byte, bearer string) ([]byte, error) {
	d.sent += len(b) + len(bearer)
	var raw []byte
	var err error
	switch d.protocol {
	case "https":
		raw, err = call(path, b, bearer)
	case "wss":
		_ = d.ws.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if err = d.ws.WriteMessage(websocket.TextMessage, b); err == nil {
			_ = d.ws.SetReadDeadline(time.Now().Add(15 * time.Second))
			_, raw, err = d.ws.ReadMessage()
		}
		if err != nil {
			return nil, errors.New("wss transport failed")
		}
	case "mqtts":
		tok := d.broker.Publish("nexus/access/v1/"+d.name+"/request", 1, false, b)
		if !tok.WaitTimeout(6*time.Second) || tok.Error() != nil {
			return nil, errors.New("mqtt puback failed")
		}
		select {
		case raw = <-d.inbox:
		case <-time.After(15 * time.Second):
			return nil, errors.New("mqtt response timeout")
		}
	}
	d.received += len(raw)
	return raw, err
}
func (d *device) legacyCall(op string) (reply, error) {
	key := d.grant.Key
	body := Map{"device_code": d.name, "product_id": 1, "version_code": "1.0.0"}
	tok := ""
	if op == "heartbeat" {
		tok = d.session
	} else {
		body["request_session"] = true
		body["license_key"] = key
	}
	id := ""
	var raw []byte
	var err error
	if d.protocol == "https" {
		raw, err = d.exchange("/access/"+op, encode(body), tok)
	} else {
		id = rand.Text()
		frame := Map{"request_id": id, "op": op, "data": body}
		if tok != "" {
			frame["token"] = tok
		}
		raw, err = d.exchange("", encode(frame), "")
	}
	if err != nil {
		return reply{}, err
	}
	bodyRaw, err := decode(raw, id, op)
	if err != nil {
		return reply{}, err
	}
	var r reply
	err = json.Unmarshal(bodyRaw, &r)
	if err != nil {
		return reply{}, errors.New("invalid response data")
	}
	return r, nil
}
func (d *device) access(op string) error {
	if op == "heartbeat" && d.session == "" {
		return errors.New("no live session")
	}
	var r reply
	var err error
	if cfg.Secure {
		r, err = d.secureCall(op)
	} else {
		r, err = d.legacyCall(op)
	}
	if err != nil {
		return err
	}
	if r.NodeID == 0 || r.LicenseID != d.grant.ID || r.ProductID != 1 || r.Mask != "tier.pro" || !r.Expiry.After(time.Now()) {
		return errors.New("entitlement mismatch")
	}
	if cfg.Shards > 0 {
		// A successful signed heartbeat must refresh the idle timeout.
		if !r.SessionExpires.After(time.Now()) || !r.SessionExpires.After(d.sessionUntil) {
			return errors.New("session expired or not refreshed")
		}
		d.sessionUntil = r.SessionExpires
	}
	if op == "heartbeat" {
		if !r.Online || r.NodeID != d.node {
			return errors.New("missing or mismatched seat")
		}
	} else {
		if cfg.Shards > 0 && r.Interval != 60 {
			return errors.New("unexpected heartbeat interval")
		}
		if !r.Bound || r.Session == "" {
			return errors.New("binding or session missing")
		}
		d.node = r.NodeID
		d.session = r.Session
	}
	return nil
}

type sample struct {
	gap      time.Duration
	Phase    string `json:"phase"`
	Op       string `json:"op"`
	Proto    string `json:"proto"`
	Elapsed  int64  `json:"us"`
	Sent     int    `json:"sent"`
	Received int    `json:"received"`
	Error    string `json:"error,omitempty"`
}
type job struct {
	d       *device
	op      string
	renewID string
}

func (j job) execute(phase string) sample {
	s := sample{Phase: phase, Op: j.op, Proto: j.d.protocol}
	var err error
	start := time.Now()
	if j.op == "renew" {
		s.Proto = "https"
		p := "/licenses/" + strconv.Itoa(int(j.d.grant.ID)) + "/renew"
		b := encode(Map{"extra_hours": 1, "operation_id": j.renewID})
		var raw []byte
		raw, err = call(p, b, cfg.Admin)
		s.Sent = len(b) + len(cfg.Admin)
		s.Received = len(raw)
		if err == nil {
			_, err = decode(raw, "", "")
		}
	} else {
		j.d.sent, j.d.received = 0, 0
		if j.op == "reconnect" {
			j.d.close()
			j.d.ws, j.d.broker = nil, nil
			err = j.d.open()
		} else if j.op == "connect" {
			err = j.d.open()
		} else {
			err = j.d.access(j.op)
		}
		s.Sent = j.d.sent
		s.Received = j.d.received
	}
	s.Elapsed = time.Since(start).Microseconds()
	if cfg.Shards > 0 && j.op == "heartbeat" && err == nil {
		now := time.Now()
		if !j.d.lastResponse.IsZero() {
			s.gap = now.Sub(j.d.lastResponse)
		}
		j.d.lastResponse = now
	}
	if err != nil {
		s.Error = err.Error()
	}
	return s
}
func stat(pid int) (int64, int) {
	root := "/proc/" + strconv.Itoa(pid)
	b, err := os.ReadFile(root + "/stat")
	check(err)
	fields := strings.Fields(string(b))
	u, e := strconv.ParseInt(fields[13], 10, 64)
	check(e)
	k, e := strconv.ParseInt(fields[14], 10, 64)
	check(e)
	pages, e := strconv.Atoi(fields[23])
	check(e)
	return u + k, pages * os.Getpagesize() / 1024
}
func cpu(start, end int64) float64 { return 1000 * float64(end-start) / float64(cfg.Clock) }
func summary(events []sample) Map {
	times := make([]int64, 0, len(events))
	bytes := 0
	errs := map[string]int{}
	for _, s := range events {
		if s.Error == "" {
			times = append(times, s.Elapsed)
			bytes += s.Sent + s.Received
		} else {
			errs[s.Error]++
		}
	}
	slices.Sort(times)
	m := Map{"attempts": len(events), "success": len(times), "errors": errs}
	if len(times) > 0 {
		for _, p := range []int{50, 95, 99} {
			m["p"+strconv.Itoa(p)+"_ms"] = float64(times[int(math.Ceil(float64(p)*float64(len(times))/100))-1]) / 1000
		}
		m["avg_body_bytes"] = bytes / len(times)
	}
	return m
}
func phase(name string, waves [][]job) Map {
	var all []sample
	s0, rss := stat(cfg.ServerPID)
	c0, _ := stat(os.Getpid())
	start := time.Now()
	done := make(chan bool)
	sampled := make(chan int, 1)
	go func() {
		tk := time.NewTicker(20 * time.Millisecond)
		defer tk.Stop()
		peak := rss
		for {
			select {
			case <-done:
				sampled <- peak
				return
			case <-tk.C:
				_, v := stat(cfg.ServerPID)
				peak = max(v, peak)
			}
		}
	}()
	for _, wave := range waves {
		items := make([]sample, len(wave))
		var wg sync.WaitGroup
		queue := make(chan int, len(wave))
		for i := range wave {
			queue <- i
		}
		close(queue)
		for i := 0; i < cfg.Workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range queue {
					items[j] = wave[j].execute(name)
				}
			}()
		}
		wg.Wait()
		all = append(all, items...)
	}
	sec := time.Since(start).Seconds()
	close(done)
	s1, last := stat(cfg.ServerPID)
	c1, _ := stat(os.Getpid())
	results := summary(all)
	results["name"] = name
	results["seconds"] = sec
	results["successful_ops_s"] = float64(results["success"].(int)) / sec
	results["server_cpu_ms"] = cpu(s0, s1)
	results["client_cpu_ms"] = cpu(c0, c1)
	results["server_peak_rss_kib"] = max(last, <-sampled)
	by := make(map[string][]sample)
	for _, s := range all {
		by[s.Proto+"/"+s.Op] = append(by[s.Proto+"/"+s.Op], s)
		by[s.Op] = append(by[s.Op], s)
		if s.Op != "renew" {
			by[s.Proto] = append(by[s.Proto], s)
		}
	}
	breakdown := map[string]Map{}
	for k, v := range by {
		breakdown[k] = summary(v)
	}
	results["detail"] = breakdown
	if cfg.Shards > 0 {
		// Merge successful per-request timings across load-generator processes.
		results["origin_ns"] = start.UnixNano()
		var gap time.Duration
		times := make([]int64, 0, len(all))
		for _, item := range all {
			if item.Error == "" {
				times = append(times, item.Elapsed)
				gap = max(gap, item.gap)
			}
		}
		results["times_us"] = times
		results["max_gap_s"] = gap.Seconds()
	}
	return results
}
func seats() int {
	var r struct {
		N int `json:"total_online"`
	}
	check(json.Unmarshal(admin("/monitor/online", nil), &r))
	return r.N
}
func run() {
	var product struct {
		ID uint `json:"id"`
	}
	check(json.Unmarshal(admin("/products", Map{"name": "bench-product"}), &product))
	if product.ID != 1 {
		log.Fatal("fresh DB required")
	}
	admin("/products/versions", Map{"product_id": product.ID, "version_code": "1.0.0", "release_method": 0})
	if cfg.Secure {
		setupSecure(product.ID)
	}
	var licenses []grant
	for left := cfg.Devices; left > 0; {
		n := min(left, 200)
		var batch []grant
		check(json.Unmarshal(admin("/licenses/batch", Map{"product_id": 1, "count": n, "max_nodes": 1, "max_concurrent": 1, "validity_hours": 720, "feature_mask": "tier.pro"}), &batch))
		if len(batch) != n {
			log.Fatal("bad issue count")
		}
		licenses = append(licenses, batch...)
		left -= n
	}
	ds := make([]*device, 0, cfg.Devices)
	for i, g := range licenses {
		d := &device{index: i, name: fmt.Sprintf("d%05d", i), grant: g, protocol: []string{"https", "wss", "mqtts"}[i%3]}
		if cfg.Secure {
			d.newSecureDevice()
		}
		ds = append(ds, d)
	}
	wave := func(kind string, round int) []job {
		js := make([]job, 0, len(ds)+len(ds)/20)
		for i, d := range ds {
			op := kind
			if kind == "enroll" {
				op = "register"
				if d.protocol != "https" && (i/3)%2 == 0 {
					op = "activate"
				}
			}
			if kind == "mixed" {
				if (i+round)%20 == 0 {
					js = append(js, job{d, "renew", fmt.Sprintf("r-%d-%d", round, i)})
				}
				op = "heartbeat"
			}
			js = append(js, job{d, op, ""})
		}
		return js
	}
	phases := []Map{}
	step := func(name, kind string, rounds int) {
		var waves [][]job
		for i := 0; i < rounds; i++ {
			waves = append(waves, wave(kind, i))
		}
		result := phase(name, waves)
		result["seats"] = seats()
		phases = append(phases, result)
		fmt.Fprintf(os.Stderr, "%s %.2fs success %d/%d seats %d\n", name, result["seconds"], result["success"], result["attempts"], result["seats"])
		if result["success"] != result["attempts"] {
			fmt.Fprintf(os.Stderr, "errors %v\n", result["errors"])
		}
	}
	runtime.GC()
	step("connect", "connect", 1)
	if phases[0]["attempts"] != phases[0]["success"] {
		log.Fatal("connection setup failed")
	}
	step("enrollment", "enroll", 1)
	step("first", "heartbeat", 1)
	step("steady", "heartbeat", cfg.SteadyRounds)
	step("mixed", "mixed", cfg.MixedRounds)
	check(json.NewEncoder(os.Stdout).Encode(phases))
	for _, d := range ds {
		d.close()
	}
}
