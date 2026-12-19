package monitor

import (
	"testing"
	"time"
)

func TestMonitorCleanup(t *testing.T) {
	for _, tc := range []struct {
		name          string
		expired, live int
	}{
		{"empty heap", 1, 0},
		{"mixed heap", 1, 1},
		{"batch", 10, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stat := NewOnlineStat()
			m := NewMonitor(stat)
			for i := range tc.expired + tc.live {
				ttl := time.Hour
				if i < tc.expired {
					ttl = -time.Second
				}
				m.HeartBeat(NewOnlineNodeKey(1, uint(i+1), 2).Key(), ttl)
			}
			m.ExpireDue()
			if len(m.GetOfflineNodes()) != tc.expired || m.heap.Len() != tc.live || stat.CountByLicense(2) != tc.live {
				t.Fatal("expiry did not release exactly the expired seats")
			}
			for _, n := range m.GetOfflineNodes() {
				node := m.nodeMap[n.ID]
				cutoff := n.ExpireTime().Add(m.maxOffline)
				m.deathCheck(n.ID, node, cutoff.Add(-time.Nanosecond))
				if node.index != -1 || m.nodeMap[n.ID] != node {
					t.Fatal("offline record must remain in the map only until retention expires")
				}
				m.deathCheck(n.ID, node, cutoff)
				m.deathCheck(n.ID, node, cutoff)
			}
			if len(m.nodeMap) != tc.live || m.heap.Len() != tc.live || stat.CountByLicense(2) != tc.live {
				t.Fatal("repeated cleanup corrupted online seats")
			}
		})
	}
}

func TestMonitorReconnect(t *testing.T) {
	const id = "1|2|3"
	stat := NewOnlineStat()
	m := NewMonitor(stat)
	for range 2 {
		m.HeartBeat(id, -time.Second)
		m.HeartBeat(id, time.Minute)
		m.ExpireDue() // the deadline before refresh has already elapsed
		n := m.nodeMap[id]
		m.deathCheck(id, n, n.expiresAt.Add(m.maxOffline))
		if m.heap.Len() != 1 || n.index != 0 || len(m.GetOnlineNodes()) != 1 || !stat.HasOnlineNode(id) {
			t.Fatal("refresh or reconnect lost its unique deadline or seat")
		}
		n.expiresAt = time.Now()
		m.ExpireDue()
		if m.heap.Len() != 0 || n.index != -1 || len(m.GetOfflineNodes()) != 1 || stat.HasOnlineNode(id) {
			t.Fatal("reconnected seat did not expire")
		}
	}
	old := m.nodeMap[id]
	m.deathCheck(id, old, old.expiresAt.Add(m.maxOffline))
	m.HeartBeat(id, time.Minute)
	m.deathCheck(id, old, old.expiresAt.Add(m.maxOffline))
	if m.nodeMap[id] == old || len(m.GetOnlineNodes()) != 1 || !stat.HasOnlineNode(id) {
		t.Fatal("delayed cleanup removed a new seat")
	}
}

func TestMonitorBackgroundExpiry(t *testing.T) {
	stat := NewOnlineStat()
	m := NewMonitor(stat)
	m.cleanupInterval = 10 * time.Millisecond
	m.maxOffline = 5 * time.Millisecond
	m.Start()
	defer m.Stop()
	m.HeartBeat("1|2|3", time.Hour)
	for range 2 {
		m.HeartBeat("1|4|3", 10*time.Millisecond)
		deadline := time.Now().Add(2 * time.Second)
		for {
			m.mu.Lock()
			_, exists := m.nodeMap["1|4|3"]
			m.mu.Unlock()
			if !exists {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("shorter deadline was never processed")
			}
			time.Sleep(time.Millisecond)
		}
		if stat.CountByLicense(3) != 1 || !stat.HasOnlineNode("1|2|3") {
			t.Fatal("cleanup affected a longer deadline")
		}
	}
}

func TestMonitorLimitTiesAndExpiredLeases(t *testing.T) {
	stat := NewOnlineStat()
	m := NewMonitor(stat)
	now := time.Now()
	for _, id := range []string{"1|10|3", "1|2|3", "1|12|3", "1|10|4"} {
		m.HeartBeat(id, time.Hour)
		m.nodeMap[id].joinedAt = now
	}
	m.HeartBeat("1|1|3", -time.Second)
	m.EnforceLicenseLimit(3, 1)
	if stat.CountByLicense(3) != 1 || !stat.HasOnlineNode("1|2|3") || !stat.HasOnlineNode("1|10|4") || m.heap.Len() != 2 {
		t.Fatal("tie did not preserve the lowest live node ID for just this license")
	}
}
