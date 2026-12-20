package accessclient

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestOneShotAccess(t *testing.T) {
	cfg := Config{op: "activate", key: "example-license", previous: "session_previous",
		identity: device{Code: "station", ProductID: 3, Version: "1.0.0"}}
	mask := ""
	past := time.Now().Add(-time.Minute)
	for _, tc := range []struct {
		name   string
		change func(*Reply)
	}{
		{"online", nil},
		{"stale reply", func(r *Reply) { r.ID = "old" }},
		{"different operation", func(r *Reply) { r.Op = "activate" }},
		{"denied", func(r *Reply) { r.Code = 403; r.Reason = "session_invalid" }},
		{"offline", func(r *Reply) { r.Data.Online = false }},
		{"different device", func(r *Reply) { r.Data.NodeID++ }},
		{"different license", func(r *Reply) { r.Data.LicenseID++ }},
		{"different product", func(r *Reply) { r.Data.ProductID++ }},
		{"expired license", func(r *Reply) { r.Data.ExpiredAt = &past }},
		{"expired session", func(r *Reply) { r.Data.SessionExpiresAt = past }},
		{"stale entitlements", func(r *Reply) { r.Data.Version-- }},
		{"missing mask", func(r *Reply) { r.Data.FeatureMask = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var first string
			calls := 0
			err := cfg.Run(func(q Request) (Reply, error) {
				calls++
				r := Reply{ID: q.ID, Op: q.Op, Code: 200, Data: snapshot{NodeID: 1, LicenseID: 2, ProductID: 3,
					SessionExpiresAt: time.Now().Add(time.Minute), Version: 5, FeatureMask: &mask}}
				switch calls {
				case 1:
					if q.ID == "" || q.Op != "activate" || q.Token != cfg.previous || !q.Data.RequestSession || q.Data.LicenseKey != cfg.key {
						t.Fatal("invalid activation request")
					}
					first = q.ID
					r.Data.SessionToken = "session_new"
				case 2:
					raw, err := json.Marshal(q)
					if err != nil || q.ID == "" || q.ID == first || q.Op != "heartbeat" || q.Token != "session_new" || q.Data != cfg.identity ||
						strings.Contains(string(raw), "license_key") || strings.Contains(string(raw), "request_session") {
						t.Fatal("expected a fresh session-only heartbeat")
					}
					r.Data.Online = true
					if tc.change != nil {
						tc.change(&r)
					}
				default:
					t.Fatal("unexpected retry")
				}
				return r, nil
			})
			if calls != 2 || (err != nil) != (tc.change != nil) {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
		})
	}
}
