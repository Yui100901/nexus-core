package api

import (
	"net/http"
	"testing"
)

func TestSeatReleasedOnUnbindAPI(t *testing.T) {
	s := newSimpleProductScenario(t, 2, 1)
	s.register(t, "a")
	s.register(t, "b")

	checkHeartbeat := func(device string, want int) {
		t.Helper()
		status, _, err := s.heartbeatRaw(device)
		if err != nil || status != want {
			t.Fatalf("heartbeat %s status = %d, want %d, err = %v", device, status, want, err)
		}
	}
	checkOnline := func(want int) {
		t.Helper()
		resp := doJSON(t, s.router, http.MethodGet, "/monitor/online", nil)
		if got := int(resp.Data.(map[string]interface{})["total_online"].(float64)); got != want {
			t.Fatalf("online = %d, want %d", got, want)
		}
	}

	checkHeartbeat("a", http.StatusOK)
	checkHeartbeat("b", http.StatusConflict)
	checkOnline(1)
	resp := doJSON(t, s.router, http.MethodDelete, "/node-bindings", map[string]interface{}{
		"node_id": s.nodes["a"], "license_id": s.licenseID,
	})
	if resp.Code != CodeOK {
		t.Fatalf("unbind code = %d", resp.Code)
	}
	checkOnline(0)
	checkHeartbeat("b", http.StatusOK)
	checkOnline(1)
}
