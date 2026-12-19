package monitor

import (
	"strings"
	"testing"
)

func TestOnlineKeyContainsOnlyIDs(t *testing.T) {
	s := NewOnlineStat()
	for _, key := range []string{"1|device|synthetic-key", "1|2|0", "1|02|3", "1|2|3|4", "1|2|"} {
		_, err := From(key)
		if err == nil || strings.Contains(err.Error(), "synthetic-key") {
			t.Fatal("must reject invalid identifiers without logging the input")
		}
		s.AddOnlineNode(key)
	}
	if len(s.Snapshot()) != 0 {
		t.Fatal("accepted invalid identifiers")
	}
	node := NewOnlineNodeKey(1, 2, 3)
	if node.Key() != "1|2|3" {
		t.Fatal("unexpected online key")
	}
	s.OnNodeStateChange(&Node{ID: node.Key()}, StateInit, StateOnline)
	s.OnNodeStateChange(&Node{ID: NewOnlineNodeKey(1, 2, 4).Key()}, StateInit, StateOnline)
	if s.CountByLicense(3) != 1 || s.CountByLicense(4) != 1 || s.CountByProduct(1) != 2 {
		t.Fatal("license identifiers should be distinct")
	}
	s.OnNodeStateChange(&Node{ID: node.Key()}, StateOnline, StateOffline)
	if s.CountByLicense(3) != 0 || s.CountByLicense(4) != 1 {
		t.Fatal("wrong license released")
	}
}

func TestSeatCountsAreIdempotent(t *testing.T) {
	s := NewOnlineStat()
	a, b := NewOnlineNodeKey(1, 2, 3), NewOnlineNodeKey(1, 4, 3)
	s.AddOnlineNode(a.Key())
	s.AddOnlineNode(a.Key())
	if s.CountOtherSeats(a) != 0 || s.CountOtherSeats(b) != 1 {
		t.Fatal("repeated heartbeat counted twice")
	}
	s.AddOnlineNode(b.Key())
	if s.CountOtherSeats(a) != 1 || s.GetConcurrentByLicenseForProduct(3, 1) != 2 {
		t.Fatal("wrong count after second allocation")
	}
	s.RemoveOnlineNode(a.Key())
	s.RemoveOnlineNode(a.Key())
	if s.CountOtherSeats(b) != 0 || s.CountOtherSeats(a) != 1 {
		t.Fatal("repeated removal changed seat count")
	}
	s.RemoveOnlineNode(b.Key())
	if len(s.occupied) != 0 || len(s.Snapshot()) != 0 {
		t.Fatal("unused counter retained")
	}
}
