package api

import (
	"crypto/sha256"
	"encoding/base32"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"nexus-core/global"
	"nexus-core/internal/totp"
	"nexus-core/persistence/model"

	"github.com/gin-gonic/gin"
)

const userFileEnv = "NEXUS_ADMIN_USERS_FILE"

func userFixture(name, role, token, seed string) string {
	row := fmt.Sprintf("  - name: %s\n    role: %s\n    token_sha256: '%x'\n", name, role, sha256.Sum256([]byte(token)))
	if seed != "" {
		row += "    totp_secret: " + base32.StdEncoding.EncodeToString([]byte(seed)) + "\n"
	}
	return row
}

func TestAdminUsersRejectInvalidConfiguration(t *testing.T) {
	t.Setenv("NEXUS_ADMIN_TOKEN", "")
	p := filepath.Join(t.TempDir(), "managers.yml")
	t.Setenv(userFileEnv, p)
	token := strings.Repeat("x", 32)
	seed := strings.Repeat("a", 20)
	valid := userFixture("chief", "admin", token, seed)
	put := func(s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte("users:\n"+s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	reject := func() {
		t.Helper()
		if err := ValidateAdminUsers(); err != badUsers {
			t.Fatal("expected generic config error")
		}
	}
	reject()
	for _, bad := range []string{
		"", valid + "---\n{}\n", valid + "    typo: true\n",
		valid + userFixture("chief", "viewer", "different", ""),
		valid + userFixture("reader", "viewer", token, ""),
		valid + userFixture("other", "operator", "different", seed),
		userFixture("other", "operator", token, seed),
		userFixture("chief", "admin", token, ""),
		valid + userFixture("foo", "viewer", "new", seed),
		valid + userFixture("foo", "owner", "new", ""),
		userFixture("admin:client", "admin", token, seed),
		strings.Replace(valid, "token_sha256", "token", 1),
		valid + "    role: viewer\n",
	} {
		put(bad)
		reject()
	}
	put(valid)
	if err := ValidateAdminUsers(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NEXUS_ADMIN_TOKEN", token)
	reject()
	t.Setenv("NEXUS_ADMIN_TOKEN", "")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(p, 0644); err != nil {
			t.Fatal(err)
		}
		reject()
		if err := os.Chmod(p, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(p, p+".link"); err != nil {
			t.Fatal(err)
		}
		t.Setenv(userFileEnv, p+".link")
		reject()
	}
	t.Setenv(userFileEnv, "")
	reject()
	defer func() {
		if recover() != badUsers {
			t.Fatal("invalid named identity directory must stop startup")
		}
	}()
	NewServer()
}

func TestNamedAdministratorRoutes(t *testing.T) {
	s := newSimpleProductScenario(t, 1, 1)
	t.Setenv("NEXUS_ADMIN_TOKEN", "")
	p := filepath.Join(t.TempDir(), "managers.yml")
	t.Setenv(userFileEnv, p)
	admin, operator, viewer := strings.Repeat("a", 32), strings.Repeat("o", 32), strings.Repeat("v", 32)
	seedA, seedO := strings.Repeat("a", 20), strings.Repeat("o", 20)
	users := "users:\n" + userFixture("owner", "admin", admin, seedA) + userFixture("ops", "operator", operator, seedO) + userFixture("reader", "viewer", viewer, "")
	if err := os.WriteFile(p, []byte(users), 0600); err != nil {
		t.Fatal(err)
	}
	router := defaultRoutes(t)
	for _, r := range router.Routes() {
		route := r.Method + " " + r.Path
		switch route {
		case "GET /health", "POST /access/register", "POST /access/heartbeat", "GET /access/ws", "POST /access/secure", "POST /node-capabilities", "POST /control-commands/:id/complete", "GET /node-control/ws":
		default:
			if !(&adminUser{role: "admin"}).allows(route) {
				t.Errorf("unclassified management endpoint %q", route)
			}
		}
	}
	router.POST("/licenses/:id/unclassified", func(c *gin.Context) { t.Error("unclassified write reached handler") })
	router.GET("/monitor/unclassified", func(c *gin.Context) { t.Error("unclassified read reached handler") })
	call := func(want int, token, method, path, body string, codes ...string) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for _, code := range codes {
			req.Header.Add("X-Nexus-OTP", code)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s got %d want %d body=%s", method, path, w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	license := "/licenses/" + uintString(s.licenseID)
	renew := `{"extra_hours":2}`
	product := `{"name":"product-otp"}`
	call(401, "", "GET", "/admin/session", "")
	call(401, testAdminToken, "GET", "/admin/session", "")
	call(200, viewer, "GET", "/products", "")
	for _, tk := range []string{viewer, operator, admin} {
		call(403, tk, "POST", license+"/unclassified", "")
		call(403, tk, "GET", "/monitor/unclassified", "")
		call(403, tk, "POST", "/node-capabilities", "")
	}
	for _, tk := range []string{viewer, operator} {
		call(403, tk, "GET", "/control-services", "")
		call(403, tk, "GET", "/audit-logs", "")
		call(403, tk, "POST", "/product/createProduct", product)
		call(403, tk, "DELETE", license, "")
		call(403, tk, "POST", "/license/deleteLicense", "")
		call(403, tk, "POST", license+"/device-grants", "")
	}
	call(403, viewer, "POST", license+"/renew", renew)
	call(403, viewer, "POST", "/license/renewLicense", renew)
	session := call(200, operator, "GET", "/admin/session", "")
	if !strings.Contains(session, `"role":"operator"`) || !strings.Contains(session, `"name":"ops"`) || !strings.Contains(session, `"otp_writes":true`) || strings.Contains(session, operator) || strings.Contains(session, "secret") {
		t.Fatal("unsafe or missing administrator metadata")
	}
	codeA := totp.Code([]byte(seedA), time.Now().Unix()/30)
	codeO := totp.Code([]byte(seedO), time.Now().Unix()/30)
	call(403, operator, "POST", license+"/renew", renew)
	call(403, operator, "POST", license+"/renew", renew, codeO, codeO)
	call(403, operator, "POST", "/products", product, codeO)
	call(200, operator, "POST", license+"/renew", renew, codeO)
	call(200, admin, "POST", "/products", product, codeA)
	router = defaultRoutes(t)
	call(403, operator, "POST", license+"/renew", renew, codeO)
	call(403, admin, "POST", "/product/createProduct", product, codeA)
	// Replace the directory and reconstruct the server. Old tokens must fail,
	// while a replacement token may not reset an authenticator's replay state.
	rotated := strings.Repeat("r", 32)
	if err := os.WriteFile(p, []byte("users:\n"+userFixture("replacement", "admin", rotated, seedA)), 0600); err != nil {
		t.Fatal(err)
	}
	router = defaultRoutes(t)
	call(401, admin, "GET", "/admin/session", "")
	call(401, operator, "GET", "/admin/session", "")
	call(200, rotated, "GET", "/admin/session", "")
	call(403, rotated, "POST", "/products", product, codeA)
	for _, who := range []string{"admin:ops", "admin:owner"} {
		var count int64
		if err := global.DB.Model(&model.AuditLog{}).Where("operator=?", who).Count(&count).Error; err != nil || count == 0 {
			t.Fatalf("audit identity %q missing (%v)", who, err)
		}
	}
}

func TestAdminOTPThrottlingRecoveryAndReplay(t *testing.T) {
	setupControlAPITest(t)
	// RFC 6238 Appendix B, SHA-1 vector truncated to six digits.
	seed := []byte("12345678901234567890")
	if got := totp.Code(seed, 59/30); got != "287082" {
		t.Fatalf("wrong RFC vector %s", got)
	}
	user := adminUser{seed: seed}
	check := func(at int64, code string) int {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/products", nil)
		c.Request.Header.Set("X-Nexus-OTP", code)
		if user.requireOTP(c, nil, time.Unix(at, 0)) {
			return 200
		}
		return w.Code
	}
	for i := 0; i < 5; i++ {
		if check(120, "abcdef") != 403 {
			t.Fatal("expected denial")
		}
	}
	if check(121, totp.Code(seed, 4)) != 429 {
		t.Fatal("missing attempt limit")
	}
	if check(180, totp.Code(seed, 4)) != 403 {
		t.Fatal("expired code accepted")
	}
	if check(180, totp.Code(seed, 5)) != 200 {
		t.Fatal("previous interval not accepted on recovery")
	}
	if check(180, totp.Code(seed, 5)) != 403 {
		t.Fatal("replay accepted")
	}
	results := make(chan int, 4)
	for n := 0; n < 4; n++ {
		go func() { results <- check(240, totp.Code(seed, 8)) }()
	}
	success := 0
	for n := 0; n < 4; n++ {
		if <-results == 200 {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("granted %d requests with one code", success)
	}
	if err := global.DB.Migrator().DropTable(&model.AdminOTP{}); err != nil {
		t.Fatal(err)
	}
	if check(300, totp.Code(seed, 10)) != 503 {
		t.Fatal("expected denial on database failure")
	}
}
