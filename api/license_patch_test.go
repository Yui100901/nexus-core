package api

import (
	"net/http"
	"testing"
	"time"
)

func TestLicensePatchRoutes(t *testing.T) {
	s := newSimpleProductScenario(t, 3, 1)
	path := "/licenses/" + uintString(s.licenseID)
	check := func(nodes, concurrent int, mask string, remark any) {
		t.Helper()
		row := doJSON(t, s.router, http.MethodGet, path, nil).Data.(map[string]any)
		if row["max_nodes"] != float64(nodes) || row["max_concurrent"] != float64(concurrent) ||
			row["feature_mask"] != mask || row["remark"] != remark {
			t.Fatal("unexpected license fields")
		}
	}
	doJSON(t, s.router, http.MethodPatch, path, map[string]any{
		"max_nodes": 3, "max_concurrent": 1, "feature_mask": "demo", "remark": "full form",
	})
	doJSON(t, s.router, http.MethodPatch, path, map[string]any{"remark": "only"})
	check(3, 1, "demo", "only")
	doJSON(t, s.router, http.MethodPost, "/license/update", map[string]any{"id": s.licenseID, "max_nodes": 0})
	check(0, 1, "demo", "only")

	for _, invalid := range []map[string]any{
		{}, {"id": s.licenseID}, {"max_nodes": 4, "max_concurrent": -1}, {"max_nodes": -1, "remark": "bad"},
		{"feature_mask": nil}, {"max_nodes": nil}, {"max_concurrent": nil}, {"validity_hours": 999},
	} {
		if code, _, err := doJSONRaw(s.router, http.MethodPatch, path, invalid); err != nil || code != http.StatusBadRequest {
			t.Fatalf("expected bad request, got %d (%v)", code, err)
		}
	}
	check(0, 1, "demo", "only")
	doJSON(t, s.router, http.MethodPatch, path, map[string]any{"remark": "", "feature_mask": ""})
	check(0, 1, "", "")
	doJSON(t, s.router, http.MethodPost, "/license/update?id="+uintString(s.licenseID), map[string]any{"remark": nil})
	check(0, 1, "", nil)
}

func TestLicenseReadReturnsActualTimesAndBindings(t *testing.T) {
	s := newSimpleProductScenario(t, 2, 1)
	path := "/licenses/" + uintString(s.licenseID)
	read := func() map[string]any {
		return doJSON(t, s.router, http.MethodGet, path, nil).Data.(map[string]any)
	}
	inactive := read()
	for _, k := range []string{"activated_at", "expired_at"} {
		if value, found := inactive[k]; !found || value != nil {
			t.Fatalf("expected explicit null %s before activation", k)
		}
	}
	if inactive["current_node_count"] != float64(0) {
		t.Fatal("expected zero bindings before activation")
	}

	s.register(t, "active")
	detail := read()
	list := doJSON(t, s.router, http.MethodGet, "/licenses?status=1", nil).Data.([]any)
	if len(list) != 1 {
		t.Fatalf("expected one active license, got %d", len(list))
	}
	lookup := doJSON(t, s.router, http.MethodPost, "/licenses/lookup", map[string]any{"license_key": s.licenseKey}).Data.(map[string]any)
	for _, row := range []map[string]any{list[0].(map[string]any), lookup, detail} {
		if row["current_node_count"] != float64(1) {
			t.Fatal("missing current binding count")
		}
		for _, key := range []string{"activated_at", "expired_at"} {
			value, _ := row[key].(string)
			if _, err := time.Parse(time.RFC3339Nano, value); err != nil || row[key] != detail[key] {
				t.Fatalf("inconsistent %s: %v", key, err)
			}
		}
	}
}
