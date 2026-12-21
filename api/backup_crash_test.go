package api

import (
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"nexus-core/domain/service"
	"nexus-core/global"
	"nexus-core/monitor"
	"nexus-core/persistence/base"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

// The marker is written from the final insert inside a real renewal transaction.
// Only the test subprocess uses the callback. There are no production fault hooks.
func TestRenewalCrashRecovery(t *testing.T) {
	if marker := os.Getenv("NEXUS_TEST_RENEW_CHILD"); marker != "" {
		f, err := os.ReadFile("crash-fixture")
		if err != nil || marker != string(f) {
			t.Fatal("missing isolated test fixture")
		}
		crashRenewalWriter(t)
		return
	}
	for _, mode := range []string{"memory", "database"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("NEXUS_SEAT_MODE", mode)
			s := newSimpleProductScenario(t, 1, 1)
			var file string
			if err := global.DB.Raw("SELECT file FROM pragma_database_list WHERE name='main'").Scan(&file).Error; err != nil || file == "" {
				t.Fatalf("test database: %v", err)
			}
			dir := filepath.Dir(file)
			t.Setenv("NEXUS_LICENSE_HMAC_FILE", filepath.Join(dir, "license-hmac.key"))
			if err := base.EnableLicenseHMAC(global.DB); err != nil {
				t.Fatal(err)
			}
			token := activateSession(t, s, "device", "")
			online := func(want float64) {
				t.Helper()
				result := doJSON(t, s.router, "GET", "/monitor/online", nil)
				if result.Data.(map[string]any)["total_online"] != want {
					t.Fatal("unexpected seat count")
				}
			}
			beat := func() {
				msg := doJSONWithToken(t, s.router, token, "POST", sessionBeatPath, sessionBody(s, "device"))
				if msg.Data.(map[string]any)["online"] != true {
					t.Fatal("device not online")
				}
				online(1)
			}
			beat()
			binding := sessionBinding(t, s, "device")
			pool, err := global.DB.DB()
			if err != nil {
				t.Fatal(err)
			}
			if err = pool.Close(); err != nil {
				t.Fatal(err)
			}
			// Close every handle before and after the child. The next open
			// must recover from WAL without a surviving writer or checkpoint.
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), binary, "-test.run=^TestRenewalCrashRecovery$")
			cmd.Dir = dir
			marker := rand.Text()
			if err := os.WriteFile(filepath.Join(dir, "crash-fixture"), []byte(marker), 0600); err != nil {
				t.Fatal(err)
			}
			cmd.Env = append(os.Environ(), "NEXUS_TEST_RENEW_CHILD="+marker)
			if err = cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			deadline := time.Now().Add(15 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(dir, "before-commit")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("renewal did not reach the uncommitted audit insert")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err = cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			if cmd.Wait() == nil {
				t.Fatal("expected abrupt termination")
			}
			if info, err := os.Stat(file + "-wal"); err != nil || info.Size() <= 32 {
				t.Fatal("missing WAL after abrupt termination")
			}
			monitor.GlobalStat = monitor.NewOnlineStat()
			monitor.GlobalMonitor = monitor.NewMonitor(monitor.GlobalStat)
			global.DB, err = base.InitDB(global.DBConnectConfig{DBType: "sqlite", DBPath: file})
			if err != nil {
				t.Fatal(err)
			}
			reopened, err := global.DB.DB()
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			var status string
			if err = global.DB.Raw("PRAGMA integrity_check").Scan(&status).Error; err != nil || status != "ok" {
				t.Fatal("SQLite integrity check failed")
			}
			base.AutoMigrate(global.DB)
			if err = base.EnableLicenseHMAC(global.DB); err != nil {
				t.Fatal(err)
			}
			check := func() {
				t.Helper()
				var lic model.License
				if err := global.DB.Take(&lic, s.licenseID).Error; err != nil || lic.ValidityHours != 26 || lic.CurrentNodeCount != 1 {
					t.Fatal("renewal or binding count mismatch")
				}
				var renewals []model.LicenseRenewal
				if err := global.DB.Find(&renewals).Error; err != nil || len(renewals) != 1 || renewals[0].OperationID != "committed" {
					t.Fatal("partial or duplicated renewal")
				}
				var audits int64
				if err := global.DB.Model(&model.AuditLog{}).Where("action='renew'").Count(&audits).Error; err != nil || audits != 1 {
					t.Fatal("partial or duplicated audit")
				}
			}
			check()
			if err := service.NewLicenseService().RenewLicense(t.Context(), service.RenewLicenseCommand{ID: s.licenseID, ExtraHours: 2, OperationID: "committed"}); err != nil {
				t.Fatal(err)
			}
			if sessionBinding(t, s, "device").ID != binding.ID {
				t.Fatal("binding changed")
			}
			if mode == "memory" {
				online(0)
			} else {
				online(1)
			}
			beat()
			check()
		})
	}
}

func crashRenewalWriter(t *testing.T) {
	if _, err := os.Stat("control-api.db"); err != nil {
		t.Fatal("missing test fixture")
	}
	var err error
	global.DB, err = base.InitDB(global.DBConnectConfig{DBType: "sqlite", DBPath: "control-api.db"})
	if err != nil {
		t.Fatal(err)
	}
	if err := base.EnableLicenseHMAC(global.DB); err != nil {
		t.Fatal(err)
	}
	var lic model.License
	if err := global.DB.Take(&lic).Error; err != nil {
		t.Fatal(err)
	}
	renew := func(id string) {
		cmd := service.RenewLicenseCommand{ID: lic.ID, ExtraHours: 2, OperationID: id}
		if err := service.NewLicenseService().RenewLicense(t.Context(), cmd); err != nil {
			t.Fatal(err)
		}
	}
	renew("committed")
	if err := global.DB.Callback().Create().After("gorm:create").Register("test:before_commit", func(tx *gorm.DB) {
		if tx.Statement.Table == "audit_log" && tx.Error == nil && tx.RowsAffected == 1 {
			if err := os.WriteFile("before-commit", nil, 0600); err != nil {
				t.Fatal(err)
			}
			time.Sleep(30 * time.Second) // killed by parent
			t.Fatal("parent failed to stop child")
		}
	}); err != nil {
		t.Fatal(err)
	}
	renew("interrupted")
	t.Fatal("missing audit insert")
}
