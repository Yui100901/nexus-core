package api

import (
	"net/http"
	"testing"
	"time"
)

func TestAPIProductReleaseValidation(t *testing.T) {
	s := newSimpleProductScenario(t, 1, 1)
	for _, method := range []int{-1, 1, 3} {
		code, resp, err := doJSONRaw(s.router, http.MethodPost, "/products/versions", map[string]any{
			"product_id": s.productID, "version_code": "invalid", "release_method": method,
		})
		if err != nil || code != http.StatusBadRequest || resp.Message == "" {
			t.Fatalf("method %d should fail with 400, got %d %v", method, code, err)
		}
	}
	data := doJSON(t, s.router, http.MethodPost, "/products/versions", map[string]any{
		"product_id": s.productID, "version_code": "held", "release_method": 2, "release_date": time.Now().Add(-time.Hour),
	}).Data.(map[string]any)
	if data["status"] != float64(0) || data["release_date"] != nil {
		t.Fatal("held draft retained old date")
	}
	payload := map[string]any{"product_id": s.productID, "version_id": data["id"], "release_date": time.Now().Add(time.Hour)}
	doJSON(t, s.router, http.MethodPost, "/products/versions/release", payload)
	delete(payload, "release_date")
	doJSON(t, s.router, http.MethodPost, "/products/versions/release", payload)
	code, _, err := doJSONRaw(s.router, http.MethodPost, "/products/versions/release", payload)
	if err != nil || code != http.StatusConflict {
		t.Fatalf("repeat publish status %d, %v", code, err)
	}
}
