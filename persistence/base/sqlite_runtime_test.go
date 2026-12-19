package base

import (
	"database/sql"
	"errors"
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

func TestSQLiteSharedWriterReservation(t *testing.T) {
	t.Setenv("NEXUS_SEAT_MODE", "database")
	// With an explicit zero timeout, a second writer must fail at BEGIN,
	// even when the first transaction hasn't executed a statement yet.
	path := filepath.Join(t.TempDir(), "shared.db") + "?_pragma=busy_timeout%280%29"
	db, err := InitDatabaseSqlite(global.DBConnectConfig{DBPath: path})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	ctx := t.Context()
	first, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback()

	reader, err := pool.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("read-only transaction blocked by reserved writer: %v", err)
	}
	defer reader.Rollback()
	var timeout int
	if err := reader.QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != 0 {
		t.Fatalf("explicit busy_timeout=%d err=%v", timeout, err)
	}
	if err := reader.Rollback(); err != nil {
		t.Fatal(err)
	}
	second, err := pool.BeginTx(ctx, nil)
	if err == nil {
		second.Rollback()
		t.Fatal("two writers began transactions on the same file")
	}
	var busy interface{ Code() int }
	if !errors.As(err, &busy) || busy.Code() != 5 {
		t.Fatalf("second writer should return SQLITE_BUSY, got %v", err)
	}
	if err := first.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := db.Transaction(func(*gorm.DB) error { return nil }); err != nil {
		t.Fatalf("writer reservation outlived rollback: %v", err)
	}
}
