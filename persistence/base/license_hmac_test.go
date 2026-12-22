package base

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"nexus-core/global"
	"nexus-core/persistence/licensekey"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func hmacDB(t *testing.T, file string) *gorm.DB {
	t.Helper()
	db, err := InitDB(global.DBConnectConfig{DBType: "sqlite", DBPath: file})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	AutoMigrate(db)
	return db
}

func TestLicenseHMACUpgradeAndKeyLoss(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("NEXUS_LICENSE_HMAC_FILE", "")
	const path = "data/license-hmac.key"
	db := hmacDB(t, "db.sqlite")
	var rows []model.License
	for i := range 260 {
		rows = append(rows, model.License{LicenseKey: fmt.Sprintf("legacy-%d-授权尾号", i)})
	}
	rows[0].LicenseKey = "short"
	if err := db.CreateInBatches(&rows, 100).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Delete(&rows[259]).Error; err != nil {
		t.Fatal(err)
	}
	// Failure on the second page must roll back every row and the marker.
	if err := db.Exec("CREATE TRIGGER fail_upgrade BEFORE UPDATE OF license_key ON license WHEN OLD.id=260 BEGIN SELECT RAISE(ABORT,'test rollback'); END").Error; err != nil {
		t.Fatal(err)
	}
	if err := EnableLicenseHMAC(db); err == nil {
		t.Fatal("failed migration did not stop startup")
	}
	var raw int64
	if err := db.Unscoped().Model(&model.License{}).Where("license_key NOT LIKE 'hmac1:%'").Count(&raw).Error; err != nil || raw != 260 {
		t.Fatal("partial migration")
	}
	if err := db.Exec("DROP TRIGGER fail_upgrade").Error; err != nil {
		t.Fatal(err)
	}
	if err := EnableLicenseHMAC(db); err != nil {
		t.Fatal(err)
	}
	key, err := os.ReadFile(path)
	if err != nil || len(key) != 32 {
		t.Fatal("missing HMAC key")
	}
	if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		t.Fatal("incorrect permissions")
	}
	if err := db.Create(&model.License{LicenseKey: "legacy-writer"}).Error; err == nil {
		t.Fatal("legacy writer inserted plaintext")
	}
	restarted := hmacDB(t, "db.sqlite")
	if err := EnableLicenseHMAC(restarted); err != nil {
		t.Fatal(err)
	}
	if err := EnableLicenseHMAC(restarted); err != nil {
		t.Fatal(err)
	}
	var saved []model.License
	if err := restarted.Unscoped().Order("id").Find(&saved).Error; err != nil || len(saved) != 260 {
		t.Fatal("missing licenses")
	}
	for i, v := range saved {
		if v.LicenseKey == rows[i].LicenseKey || v.LicenseKey != licensekey.Storage(restarted, rows[i].LicenseKey) || v.DeletedAt.Valid != rows[i].DeletedAt.Valid || licensekey.Hint(v.LicenseKey) != licensekey.Hint(rows[i].LicenseKey) {
			t.Fatal("migration lost a key, archive flag or hint")
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := EnableLicenseHMAC(hmacDB(t, "db.sqlite")); err == nil {
		t.Fatal("missing key accepted")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("missing key replaced")
	}
	if err := os.WriteFile(path, make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}
	if err := EnableLicenseHMAC(hmacDB(t, "db.sqlite")); err == nil {
		t.Fatal("wrong key accepted")
	}
	if err := os.WriteFile(path, key, 0600); err != nil {
		t.Fatal(err)
	}
	if err := EnableLicenseHMAC(hmacDB(t, "db.sqlite")); err != nil {
		t.Fatal(err)
	}
}

func TestLicenseHMACConcurrentStartup(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "db.sqlite")
	key := filepath.Join(dir, "private", "key")
	t.Setenv("NEXUS_LICENSE_HMAC_FILE", key)
	dbs := []*gorm.DB{hmacDB(t, file), hmacDB(t, file)}
	ch := make(chan error, len(dbs))
	for _, db := range dbs {
		go func() { ch <- EnableLicenseHMAC(db) }()
	}
	for range dbs {
		if err := <-ch; err != nil {
			t.Fatal(err)
		}
	}
	if licensekey.Storage(dbs[0], "same") != licensekey.Storage(dbs[1], "same") {
		t.Fatal("inconsistent key across handles")
	}
	if err := os.WriteFile(key, []byte("wrong-length"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := EnableLicenseHMAC(hmacDB(t, file)); err == nil {
		t.Fatal("invalid key length accepted")
	}
}

func TestLicenseProtectionIsolatedByHandle(t *testing.T) {
	const raw = "same-test-value"
	first := hmacDB(t, ":memory:")
	second := hmacDB(t, ":memory:")
	if err := licensekey.Enable(first, filepath.Join(t.TempDir(), "key")); err != nil {
		t.Fatal(err)
	}
	stored := licensekey.Storage(first, raw)
	if err := licensekey.Enable(second, filepath.Join(t.TempDir(), "key")); err != nil {
		t.Fatal(err)
	}
	other := licensekey.Storage(second, raw)
	if stored == raw || other == raw || stored == other {
		t.Fatal("expected distinct protected values for different keys")
	}
	if err := first.WithContext(t.Context()).Transaction(func(tx *gorm.DB) error {
		if licensekey.Storage(tx, raw) != stored {
			return fmt.Errorf("transaction lost its handle's HMAC key")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
