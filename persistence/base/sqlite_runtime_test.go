package base

import (
	"os"
	"path/filepath"
	"testing"

	"nexus-core/global"
	"nexus-core/persistence/model"

	"gorm.io/gorm"
)

func TestSQLiteInitialDatabaseAndRestart(t *testing.T) {
	for _, path := range []string{global.DefaultSQLitePath, "custom/saved.sqlite"} {
		t.Run(filepath.Base(path), func(t *testing.T) {
			t.Chdir(t.TempDir())
			if err := os.MkdirAll("data", 0700); err != nil {
				t.Fatal(err)
			}
			const legacy = "unrelated old database"
			if err := os.WriteFile("data/test.db", []byte(legacy), 0600); err != nil {
				t.Fatal(err)
			}
			open := func() (*gorm.DB, func()) {
				db, err := InitDB(global.DBConnectConfig{DBType: "sqlite", DBPath: path})
				if err != nil {
					t.Fatal(err)
				}
				sqlDB, err := db.DB()
				if err != nil {
					t.Fatal(err)
				}
				AutoMigrate(db)
				return db, func() {
					if err := sqlDB.Close(); err != nil {
						t.Fatal(err)
					}
				}
			}
			db, closeDB := open()
			for _, m := range []any{&model.Product{}, &model.License{}, &model.NodeLicenseBinding{}, &model.AuditLog{}} {
				var n int64
				if err := db.Model(m).Count(&n).Error; err != nil || n != 0 {
					t.Fatalf("initial %T: count=%d error=%v", m, n, err)
				}
			}
			if err := db.Create(&model.Product{Name: "restart-fixture"}).Error; err != nil {
				t.Fatal(err)
			}
			closeDB()
			db, closeDB = open()
			defer closeDB()
			var n int64
			if err := db.Model(&model.Product{}).Where("name = ?", "restart-fixture").Count(&n).Error; err != nil || n != 1 {
				t.Fatalf("restart count=%d error=%v", n, err)
			}
			data, err := os.ReadFile("data/test.db")
			if err != nil || string(data) != legacy {
				t.Fatal("legacy database modified")
			}
		})
	}
}
