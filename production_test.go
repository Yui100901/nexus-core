package main

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"nexus-core/domain/service"
	"nexus-core/global"
	"nexus-core/persistence/base"
	"nexus-core/persistence/licensekey"
	"nexus-core/persistence/model"
)

func productionFixture(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	keys := filepath.Join(dir, "keys")
	if err := os.Mkdir(keys, 0700); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"NEXUS_PRODUCTION": "true", "NEXUS_TRANSPORT": "proxy", "NEXUS_TLS_CERT_FILE": "", "NEXUS_TLS_KEY_FILE": "",
		"NEXUS_ADMIN_TOKEN": strings.Repeat("s3cr3t", 7), "NEXUS_ACCESS_KEY_DIR": keys,
		"NEXUS_LICENSE_HMAC_FILE": filepath.Join(dir, "hmac.key"), "GIN_MODE": "release",
	} {
		t.Setenv(k, v)
	}
	path := filepath.Join(dir, "state 100%.db")
	return path, `port: 8042
db_list:
  default_db_name: prod
  connect_list:
    - name: prod
      db_type: sqlite
      db_path: '` + path + `'
      max_open_conns: 1
`
}

func saveConfig(t *testing.T, raw string) {
	t.Helper()
	if err := os.WriteFile("config-dev.yml", []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestProductionPreflight(t *testing.T) {
	path, raw := productionFixture(t)
	check := func(t *testing.T) {
		t.Helper()
		cfg, mode, err := startupConfig([]string{"--init-production"})
		if err == nil {
			var server *http.Server
			server, err = newTransport(cfg, http.NotFoundHandler())
			if err == nil {
				err = prepareProduction(cfg, server, mode.initialize)
			}
		}
		if err == nil || strings.Contains(err.Error(), "s3cr3t") {
			t.Fatal("expected redacted startup failure")
		}
		for _, p := range []string{path, global.DefaultSQLitePath, os.Getenv("NEXUS_LICENSE_HMAC_FILE")} {
			if _, err := os.Lstat(p); !os.IsNotExist(err) {
				t.Fatalf("unexpected state created at %q", p)
			}
		}
	}
	check(t) // missing config
	for name, body := range map[string]string{
		"yaml": "port: s3cr3t", "unknown": raw + "typo: s3cr3t\n", "extra": raw + "---\nport: 80\n",
		"missing_db": "port: 8080", "missing_port": strings.TrimPrefix(raw, "port: 8042\n"),
		"mismatch": strings.Replace(raw, "prod", "oops", 1), "driver": strings.Replace(raw, "sqlite", "mysql", 1),
		"pool":   strings.Replace(raw, "max_open_conns: 1", "max_open_conns: 0", 1),
		"memory": strings.Replace(raw, path, ":memory:", 1), "relative": strings.Replace(raw, path, "data/site.db", 1),
		"options": strings.Replace(raw, path, path+"?_pragma=synchronous(OFF)", 1),
		"browser": raw + "auto_open_browser: true\n", "swagger": raw + "swagger_enabled: true\n",
		"mqtt": raw + "mqtt_access: {enabled: true, broker_url: 'tcp://127.0.0.1:1883'}\n",
	} {
		t.Run(name, func(t *testing.T) { saveConfig(t, body); check(t) })
	}
	saveConfig(t, raw)
	for name, value := range map[string]string{
		"NEXUS_PRODUCTION": "tru", "NEXUS_TRANSPORT": "local", "NEXUS_ADMIN_TOKEN": "s3cr3t",
		"NEXUS_ACCESS_KEY_DIR": "./data", "NEXUS_LICENSE_HMAC_FILE": "./key",
	} {
		t.Run(name, func(t *testing.T) { t.Setenv(name, value); check(t) })
	}
	t.Run("stale WAL", func(t *testing.T) {
		if err := os.WriteFile(path+"-wal", []byte("stale"), 0600); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(path + "-wal")
		check(t)
	})
	if runtime.GOOS != "windows" {
		if err := os.Chmod(os.Getenv("NEXUS_ACCESS_KEY_DIR"), 0755); err != nil {
			t.Fatal(err)
		}
		check(t)
	}
}

// The initializer must close its database and exit before starting workers or
// HTTP. Run it out-of-process so the normal startup proof uses fresh handles.
func TestProductionBootstrap(t *testing.T) {
	if os.Getenv("NEXUS_TEST_INITIALIZER") == "1" {
		os.Args = []string{os.Args[0], "--init-production"}
		main()
		return
	}
	path, raw := productionFixture(t)
	saveConfig(t, raw)
	run := func(wantSuccess bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProductionBootstrap$")
		cmd.Env = append(os.Environ(), "NEXUS_TEST_INITIALIZER=1")
		log, err := cmd.CombinedOutput()
		if ctx.Err() != nil || (err == nil) != wantSuccess || bytes.Contains(log, []byte("s3cr3t")) {
			t.Fatalf("unexpected initializer result %v or unredacted output", err)
		}
	}
	run(true)
	hmac := os.Getenv("NEXUS_LICENSE_HMAC_FILE")
	files := map[string][]byte{}
	for _, p := range []string{path, hmac} {
		b, err := os.ReadFile(p)
		if err != nil || len(b) == 0 {
			t.Fatalf("initialization incomplete: %v", err)
		}
		files[p] = b
	}
	run(false)
	for p, b := range files {
		if after, err := os.ReadFile(p); err != nil || !bytes.Equal(b, after) {
			t.Fatal("repeat initialization changed state")
		}
	}
	cfg, mode, err := startupConfig(nil)
	if err != nil || !mode.production || mode.initialize {
		t.Fatal("normal startup", err)
	}
	if err := prepareProduction(cfg, &http.Server{}, false); err != nil {
		t.Fatal(err)
	}
	db, err := base.InitDB(cfg.DBConfig.ConnectList[0])
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := licensekey.VerifyExisting(db, hmac); err != nil {
		t.Fatal(err)
	}
	if err := base.EnableLicenseHMAC(db); err != nil {
		t.Fatal(err)
	}
	oldDB := global.DB
	global.DB = db
	defer func() { global.DB = oldDB }()
	product := model.Product{Name: "production-test"}
	if err := db.Create(&product).Error; err != nil {
		t.Fatal(err)
	}
	access, err := service.ConfigureAccess(t.Context(), product.ID, "enable")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.ValidateApplicationKeys(db); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(os.Getenv("NEXUS_ACCESS_KEY_DIR"), access.Profile.AppKey+".key")); err != nil {
		t.Fatal(err)
	}
	if err := service.ValidateApplicationKeys(db); err == nil {
		t.Fatal("accepted missing application key")
	}
	if err := os.WriteFile(hmac, bytes.Repeat([]byte{9}, 32), 0600); err != nil {
		t.Fatal(err)
	}
	if err := licensekey.VerifyExisting(db, hmac); err == nil {
		t.Fatal("accepted unrelated HMAC key")
	}
	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// Simulate loss after validation, including on a replacement connection.
	if _, err := base.InitDB(cfg.DBConfig.ConnectList[0]); err == nil {
		t.Fatal("SQLite created an unexpected database")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("database was silently recreated")
	}
	if err := os.WriteFile(path, []byte("unrelated file"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := base.InitDB(cfg.DBConfig.ConnectList[0]); err == nil {
		t.Fatal("accepted an invalid SQLite database")
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "unrelated file" {
		t.Fatal("corrupt file replaced")
	}
}
