package api

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"nexus-core/global"
	"nexus-core/persistence/model"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm/logger"
)

// Capture all normal application log sinks, including GORM's fallback logger.
// Tests using this helper must not run in parallel.
func captureLicenseLogs(t *testing.T) func() []byte {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "app.log"))
	if err != nil {
		t.Fatal(err)
	}
	out, standard := os.Stdout, log.Writer()
	access, recovery, sql := gin.DefaultWriter, gin.DefaultErrorWriter, logger.Default
	t.Cleanup(func() {
		os.Stdout = out
		log.SetOutput(standard)
		gin.DefaultWriter, gin.DefaultErrorWriter, logger.Default = access, recovery, sql
		_ = f.Close()
	})
	os.Stdout = f
	log.SetOutput(f)
	gin.DefaultWriter, gin.DefaultErrorWriter = f, f
	logger.Default = logger.New(log.New(f, "", 0), logger.Config{LogLevel: logger.Info})
	return func() []byte {
		data, err := os.ReadFile(f.Name())
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
}

func TestLicenseKeysOnlyReturnedAtIssuance(t *testing.T) {
	readLogs := captureLicenseLogs(t)
	s := newSimpleProductScenario(t, 2, 1)
	router := s.router
	s.router = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		router.ServeHTTP(w, r)
		if r.Method == http.MethodPost {
			switch r.URL.Path {
			case "/licenses", "/licenses/batch", "/licenses/lookup", "/license/createLicense":
				if w.Header().Get("Cache-Control") != "no-store" {
					t.Error("missing no-store on sensitive response")
				}
			}
		}
	})
	single := doJSON(t, s.router, http.MethodPost, "/license/createLicense", map[string]any{
		"product_id": s.productID, "validity_hours": 24, "max_nodes": 2, "max_concurrent": 1,
	}).Data.(map[string]any)
	batch := doJSON(t, s.router, http.MethodPost, "/licenses/batch", map[string]any{
		"product_id": s.productID, "validity_hours": 24, "max_nodes": 2, "max_concurrent": 1, "count": 2,
	}).Data.([]any)
	if len(batch) != 2 || len(s.licenseKey) < 9 {
		t.Fatal("missing issued license keys")
	}
	suffix := s.licenseKey[len(s.licenseKey)-4:]
	sameHint := "synthetic-legacy-" + suffix
	const invalidKey = "unknown-synthetic-license-key"
	keys := []string{s.licenseKey, sameHint, invalidKey, single["license_key"].(string)}
	for _, row := range batch {
		data := row.(map[string]any)
		key := data["license_key"].(string)
		if len(key) < 9 || data["license_key_hint"] != "****"+key[len(key)-4:] {
			t.Fatal("invalid one-time batch result")
		}
		keys = append(keys, key)
	}
	// Simulate an existing deployment with two keys sharing their display suffix.
	otherID := uint(batch[0].(map[string]any)["id"].(float64))
	if err := global.DB.Model(&model.License{}).Where("id = ?", otherID).Update("license_key", sameHint).Error; err != nil {
		t.Fatal(err)
	}
	assertRedacted := func(data []byte) {
		t.Helper()
		for _, key := range keys {
			if bytes.Contains(data, []byte(key)) {
				t.Fatal("found a complete license key outside issuance")
			}
		}
	}
	call := func(method, path string, body any, want int) any {
		t.Helper()
		status, res, err := doJSONRaw(s.router, method, path, body)
		if err != nil || status != want {
			t.Fatalf("HTTP status %d, want %d, decode error %v", status, want, err)
		}
		encoded, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		assertRedacted(encoded)
		if bytes.Contains(encoded, []byte(`"license_key":`)) {
			t.Fatal("unexpected raw key field")
		}
		return res.Data
	}
	get := func(path string) any { t.Helper(); return call(http.MethodGet, path, nil, http.StatusOK) }
	post := func(path string, body any) any { t.Helper(); return call(http.MethodPost, path, body, http.StatusOK) }

	for _, path := range []string{"/license-keys/" + s.licenseKey, "/license/getByKey?key=" + s.licenseKey, "/licenses?license_key=" + s.licenseKey} {
		call(http.MethodGet, path, nil, http.StatusGone)
	}
	for _, value := range []string{s.licenseKey, "a_b", "%25"} {
		call(http.MethodGet, "/licenses?license_key_suffix="+value, nil, http.StatusBadRequest)
	}
	call(http.MethodPost, "/licenses/lookup", map[string]any{"license_key": invalidKey}, http.StatusNotFound)
	call(http.MethodPost, "/access/register", map[string]any{
		"product_id": s.productID, "device_code": "invalid", "version_code": "1.0.0", "license_key": invalidKey,
	}, http.StatusBadRequest)
	get("/licenses")
	get("/licenses/" + uintString(s.licenseID))
	get("/license/getByID?id=" + uintString(s.licenseID))
	hints := map[uint]string{}
	for _, item := range get("/licenses?license_key_suffix=" + suffix).([]any) {
		row := item.(map[string]any)
		hints[uint(row["id"].(float64))] = row["license_key_hint"].(string)
	}
	if hints[s.licenseID] != "****"+suffix || hints[otherID] != hints[s.licenseID] {
		t.Fatal("expected both IDs with the same display hint")
	}
	nodeIDs := map[uint]uint{}
	for id, key := range map[uint]string{s.licenseID: s.licenseKey, otherID: sameHint} {
		lookup := post("/licenses/lookup", map[string]any{"license_key": key}).(map[string]any)
		if uint(lookup["id"].(float64)) != id {
			t.Fatal("lookup confused two licenses")
		}
		input := map[string]any{
			"product_id": s.productID, "device_code": "redaction-" + uintString(id), "version_code": "1.0.0", "license_key": key,
		}
		registered := post("/access/register", input).(map[string]any)
		nodeIDs[id] = uint(registered["node_id"].(float64))
		post("/access/heartbeat", input)
	}
	online := get("/monitor/online").(map[string]any)
	if online["total_online"] != float64(2) || len(online["by_license"].([]any)) != 2 {
		t.Fatal("licenses sharing a hint must count independently")
	}
	post("/nodes/"+uintString(nodeIDs[s.licenseID])+"/force-offline", map[string]any{})
	remaining := get("/monitor/online").(map[string]any)["nodes"].([]any)
	if len(remaining) != 1 || uint(remaining[0].(map[string]any)["license_id"].(float64)) != otherID {
		t.Fatal("force offline removed an unrelated license")
	}
	path := "/licenses/" + uintString(s.licenseID)
	call(http.MethodDelete, path+"/bindings", nil, http.StatusOK)
	post(path+"/revoke", nil)
	post(path+"/restore", nil)
	if len(get("/audit-logs?page_size=200").([]any)) == 0 {
		t.Fatal("expected audit records")
	}
	logs := readLogs()
	if !bytes.Contains(logs, []byte("POST /access/heartbeat")) || !bytes.Contains(logs, []byte("GET /license-keys/:key")) {
		t.Fatal("expected access logs with route templates")
	}
	assertRedacted(logs)
}

func TestLicenseKeyAbsentFromRecoveryAndApplicationLogs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupControlAPITest(t)
	readLogs := captureLicenseLogs(t)
	const secret = "12345678123456781234567812345678"
	r := NewServer()
	r.GET("/license-keys/:key", func(c *gin.Context) {
		c.Request.Header.Set("X-Trace-ID", secret)
		c.Request.Header.Set("X-Request-ID", secret)
		global.GetLogger(c).Print("lookup interrupted")
		panic(secret)
	})
	// Recovery deliberately returns an empty 500 response.
	status, _, _ := doJSONRaw(r, http.MethodGet, "/license-keys/"+secret+"?key="+secret, nil)
	logs := readLogs()
	if status != http.StatusInternalServerError || !bytes.Contains(logs, []byte("lookup interrupted")) {
		t.Fatalf("missing diagnostic log or recovery, status %d", status)
	}
	if bytes.Contains(logs, []byte(secret)) {
		t.Fatal("application or recovery log leaked a credential")
	}
}
