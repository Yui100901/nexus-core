package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nexus-core/domain/service"
	"nexus-core/global"
	"nexus-core/persistence/base"

	"github.com/gin-gonic/gin"
)

// The test process serves one router. The peer is a separate process, with
// its own connection pool, monitor and locks. Only the SQLite file is shared.
func TestSharedSeatPeer(t *testing.T) {
	path := os.Getenv("NEXUS_TEST_PEER_DB")
	if path == "" {
		t.Skip("child process only")
	}
	var err error
	global.DB, err = base.InitDatabaseSqlite(global.DBConnectConfig{DBPath: path})
	if err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	router := NewServer()
	NewAccessController().RegisterRoutes(router)
	NewMonitorController().RegisterRoutes(router)
	server := httptest.NewServer(router)
	if err := os.WriteFile(os.Getenv("NEXUS_TEST_PEER_READY"), []byte(server.URL), 0600); err != nil {
		t.Fatal(err)
	}
	select {} // The parent kills us without a graceful shutdown.
}

func startSeatPeer(t *testing.T) (string, func()) {
	t.Helper()
	var path string
	if err := global.DB.Raw("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&path).Error; err != nil || path == "" {
		t.Fatalf("locate shared test database: %v", err)
	}
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSharedSeatPeer$")
	cmd.Env = append(os.Environ(), "NEXUS_TEST_PEER_DB="+path, "NEXUS_TEST_PEER_READY="+ready)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	kill := sync.OnceFunc(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	t.Cleanup(kill)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if addr, err := os.ReadFile(ready); err == nil && len(addr) > 0 {
			return string(addr), kill
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("peer did not start")
	return "", nil
}

func TestSharedSeatsAcrossProcesses(t *testing.T) {
	t.Setenv("NEXUS_SEAT_MODE", "database")
	scenario := newSimpleProductScenario(t, 3, 1)
	for _, code := range []string{"a", "b", "c"} {
		scenario.register(t, code)
	}
	local := httptest.NewServer(scenario.router)
	defer local.Close()
	peer, kill := startSeatPeer(t)

	client := &http.Client{Timeout: 5 * time.Second}
	beat := func(addr, key, code string) int {
		payload := sessionBody(scenario, code)
		isSession := strings.HasPrefix(key, service.SessionTokenPrefix)
		if !isSession {
			payload["license_key"] = key
		}
		body, _ := json.Marshal(payload)
		req, err := http.NewRequest(http.MethodPost, addr+"/access/heartbeat", bytes.NewReader(body))
		if err != nil {
			t.Error(err)
			return 0
		}
		req.Header.Set("Content-Type", "application/json")
		if isSession {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Errorf("heartbeat: %v", err)
			return 0
		}
		defer resp.Body.Close()
		var result CommonResponse
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			t.Error(err)
			return 0
		}
		if resp.StatusCode == 409 && result.Reason != "binding_unbound" &&
			(result.Reason != "seat_limit_reached" || result.Retryable == nil || !*result.Retryable) {
			t.Errorf("unexpected heartbeat rejection: %s", result.Reason)
		}
		return resp.StatusCode
	}
	summary := func(addr string) service.OnlineSummaryData {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, addr+"/monitor/online", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testAdminToken)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var response struct {
			Data service.OnlineSummaryData `json:"data"`
		}
		if err := json.NewDecoder(res.Body).Decode(&response); err != nil || res.StatusCode != 200 {
			t.Fatalf("online summary status=%d error=%v", res.StatusCode, err)
		}
		return response.Data
	}
	check := func(total int) service.OnlineSummaryData {
		t.Helper()
		a, b := summary(local.URL), summary(peer)
		if !reflect.DeepEqual(a, b) || a.TotalOnline != total || len(a.Nodes) != total {
			t.Fatalf("inconsistent summaries for %d seats: %+v, %+v", total, a, b)
		}
		return a
	}
	race := func(key, a, b string) (int, int) {
		start := make(chan struct{})
		result := make(chan int, 1)
		go func() { <-start; result <- beat(peer, key, b) }()
		close(start)
		return beat(local.URL, key, a), <-result
	}
	key := scenario.licenseKey
	x, y := race(key, "a", "b")
	winner, loser := "a", "b"
	if x == 409 && y == 200 {
		winner, loser = loser, winner
	} else if x != 200 || y != 409 {
		t.Fatalf("last seat results = %d, %d", x, y)
	}
	if beat(local.URL, key, winner) != 200 || beat(peer, key, winner) != 200 || check(1).Nodes[0].DeviceCode != winner {
		t.Fatal("switching instances failed to refresh a single seat")
	}
	kill()
	peer, kill = startSeatPeer(t)
	if beat(peer, key, loser) != 409 || check(1).Nodes[0].DeviceCode != winner {
		t.Fatal("restart lost the last heartbeat")
	}
	doJSON(t, scenario.router, http.MethodDelete, "/node-bindings", map[string]any{"license_id": scenario.licenseID, "node_id": scenario.nodes[winner]})
	check(0)
	if beat(peer, key, loser) != 200 || beat(peer, key, winner) == 200 {
		t.Fatal("unbind failed to hand off the seat")
	}
	check(1)
	token := activateSession(t, scenario, loser, "")
	if beat(peer, token, loser) != 200 || beat(local.URL, token, loser) != 200 {
		t.Fatal("sessions and legacy heartbeats should share a binding")
	}
	check(1)
	revoke := map[string]any{"license_id": scenario.licenseID, "node_id": scenario.nodes[loser]}
	doJSON(t, scenario.router, http.MethodDelete, "/node-bindings/session", revoke)
	check(0)
	if beat(peer, token, loser) != 403 || beat(peer, key, "c") != 200 {
		t.Fatal("revoked session still valid or occupying a seat")
	}
	doJSON(t, scenario.router, http.MethodPost, "/licenses/"+uintString(scenario.licenseID)+"/force-offline", nil)
	check(0)
	if beat(peer, key, "c") != 403 {
		t.Fatal("peer readmitted a legacy client without registration")
	}
	kill()
	peer, kill = startSeatPeer(t)
	if beat(peer, key, "c") != 403 {
		t.Fatal("peer restart cleared forced sign-out")
	}
	scenario.register(t, "c")
	if beat(peer, key, "c") != 200 || beat(peer, key, loser) != 403 {
		t.Fatal("legacy registration must release only that binding")
	}
	scenario.register(t, loser)
	check(1)

	doJSON(t, scenario.router, http.MethodDelete, "/node-bindings/session", revoke)
	check(1)

	// C joined first. Refresh it on the other process, restart that peer,
	// then downgrade without disturbing C or waiting out the idle timeout.
	path := "/licenses/" + uintString(scenario.licenseID)
	doJSON(t, scenario.router, http.MethodPatch, path, map[string]any{"max_concurrent": 2})
	if beat(local.URL, key, loser) != 200 || beat(peer, key, "c") != 200 {
		t.Fatal("could not fill both seats")
	}
	check(2)
	kill()
	peer, _ = startSeatPeer(t)
	doJSON(t, scenario.router, http.MethodPatch, path, map[string]any{"max_concurrent": 1})
	if check(1).Nodes[0].DeviceCode != "c" || beat(peer, key, loser) != 409 || beat(peer, key, "c") != 200 {
		t.Fatal("downgrade did not preserve the earliest active lease across processes")
	}

	// Exercise N and unlimited licenses over the same devices and connections.
	var unlimitedID uint
	for _, limit := range []int{2, 0} {
		data := doJSON(t, scenario.router, http.MethodPost, "/licenses", map[string]any{
			"product_id": scenario.productID, "validity_hours": 24, "max_nodes": 3, "max_concurrent": limit,
		}).Data.(map[string]any)
		if limit == 0 {
			unlimitedID = uint(data["id"].(float64))
		}
		other := *scenario
		other.licenseKey = data["license_key"].(string)
		for _, code := range []string{"a", "b", "c"} {
			other.register(t, code)
		}
		x, y = race(other.licenseKey, "a", "b")
		if x != 200 || y != 200 {
			t.Fatalf("limit %d rejected initial applicants: %d, %d", limit, x, y)
		}
		want := 409
		if limit == 0 {
			want = 200
		}
		if got := beat(peer, other.licenseKey, "c"); got != want {
			t.Fatalf("limit %d third heartbeat = %d, want %d", limit, got, want)
		}
	}
	all := check(6)
	if len(all.ByProduct) != 1 || all.ByProduct[0].Count != 6 || all.ByProduct[0].Key != strconv.FormatUint(uint64(scenario.productID), 10) ||
		len(all.ByLicense) != 3 || all.ByLicense[0].Count != 1 || all.ByLicense[1].Count != 2 || all.ByLicense[2].Count != 3 {
		t.Fatalf("incorrect aggregation: %+v", all)
	}

	// C holds the first seat on the original license and the last on the
	// unlimited one. Reducing the latter must affect only that exact pair.
	doJSON(t, scenario.router, http.MethodPatch, "/licenses/"+uintString(unlimitedID), map[string]any{"max_concurrent": 2})
	if after := check(5); after.Nodes[0].LicenseID != scenario.licenseID || after.Nodes[0].DeviceCode != "c" {
		t.Fatalf("downgrade affected a different license: %+v", after)
	}
}

// Race registration and administrative writes against a different process.
// A process-local seatLifecycle lock cannot protect this SQLite file.
func TestSharedSeatConcurrentEnrollmentAndBan(t *testing.T) {
	t.Setenv("NEXUS_SEAT_MODE", "database")
	s := newSimpleProductScenario(t, 2, 1)
	peer, kill := startSeatPeer(t)
	client := &http.Client{Timeout: 5 * time.Second}
	payload := func(device string) gin.H {
		body := sessionBody(s, device)
		body["license_key"] = s.licenseKey
		return body
	}
	remote := func(path, device string) CommonResponse {
		body, _ := json.Marshal(payload(device))
		response, err := client.Post(peer+path, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Errorf("peer %s: %v", path, err)
			return CommonResponse{}
		}
		defer response.Body.Close()
		var result CommonResponse
		if err := json.NewDecoder(response.Body).Decode(&result); err != nil || response.StatusCode != result.Code {
			t.Errorf("peer %s status=%d code=%d err=%v", path, response.StatusCode, result.Code, err)
		}
		return result
	}
	pair := func(localPath string, body gin.H, peerPath, device string) (CommonResponse, CommonResponse) {
		t.Helper()
		done := make(chan CommonResponse, 1)
		go func() { done <- remote(peerPath, device) }()
		status, local, err := doJSONRaw(s.router, "POST", localPath, body)
		other := <-done
		if err != nil || local.Code != status {
			t.Fatalf("local %s status=%d code=%d err=%v", localPath, status, local.Code, err)
		}
		return local, other
	}
	const register = "/access/register"
	a, b := pair(register, payload("A"), register, "A")
	if a.Code != 200 || b.Code != 200 {
		t.Fatalf("concurrent same-device registration: %d, %d", a.Code, b.Code)
	}
	x, y := a.Data.(map[string]any), b.Data.(map[string]any)
	if x["node_id"] != y["node_id"] || x["binding_established"] == y["binding_established"] {
		t.Fatal("duplicate registration must create one binding on one node")
	}
	node := uint(x["node_id"].(float64))
	a, b = pair(register, payload("B"), register, "C")
	if a.Code == 409 {
		a, b = b, a
	}
	if a.Code != 200 || b.Code != 409 || b.Reason != "binding_limit_reached" {
		t.Fatalf("last binding: %d, %d (%s)", a.Code, b.Code, b.Reason)
	}
	if remote(sessionBeatPath, "A").Code != 200 {
		t.Fatal("initial heartbeat failed")
	}
	ban, beat := pair("/nodes/"+uintString(node)+"/ban", gin.H{}, sessionBeatPath, "A")
	// The ban can commit before preflight, between its reads, or before the
	// epoch check. Only a heartbeat committed first may return success.
	validBeat := beat.Code == 200 || (beat.Code == 403 && beat.Reason == "node_banned") ||
		(beat.Code == 409 && (beat.Reason == "registration_changed" || beat.Reason == "node_inactive"))
	if ban.Code != 200 || !validBeat {
		t.Fatalf("concurrent ban=%d, heartbeat=%d (%s)", ban.Code, beat.Code, beat.Reason)
	}
	kill()
	peer, _ = startSeatPeer(t)
	if denied := remote(sessionBeatPath, "A"); denied.Code != 403 || denied.Reason != "node_banned" {
		t.Fatal("restart lost the ban")
	}
	var count, bound, online, audits int
	err := global.DB.Raw(`SELECT current_node_count,
		(SELECT count(*) FROM node_license_binding WHERE license_id = license.id AND status = 1 AND deleted_at IS NULL),
		(SELECT count(*) FROM node_license_binding WHERE license_id = license.id AND seat_until_ns > 0),
		(SELECT count(*) FROM audit_log WHERE resource_type = 'node' AND resource_id = ? AND action = 'ban')
		FROM license WHERE id = ?`, node, s.licenseID).Row().Scan(&count, &bound, &online, &audits)
	if err != nil || count != 2 || bound != 2 || online != 0 || audits != 1 {
		t.Fatalf("count=%d bound=%d online=%d bans=%d err=%v", count, bound, online, audits, err)
	}
}
