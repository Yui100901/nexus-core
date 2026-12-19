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
	for _, mode := range []string{"memory", "database"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("NEXUS_SEAT_MODE", mode)
			checkWriterReservation(t)
		})
	}
}

func checkWriterReservation(t *testing.T) {
	t.Helper()
	// With an explicit zero timeout, a second writer must fail at BEGIN,
	// even when the first transaction hasn't executed a statement yet.
	path := filepath.Join(t.TempDir(), "shared.db") + "?_pragma=busy_timeout%280%29"
	maxOpen := 2
	db, err := InitDB(global.DBConnectConfig{DBType: "sqlite", DBPath: path, MaxOpenConns: &maxOpen})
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
	var n int
	if err := pool.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master").Scan(&n); err != nil {
		t.Fatalf("query blocked by reserved writer: %v", err)
	}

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

func TestSQLiteDefaultsWithoutConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("NEXUS_SEAT_MODE", "memory")
	db := InitDBManager(global.LoadConfig().DBConfig).GetDefaultDB()
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	checkSQLiteSettings(t, pool, "wal", 2, 5000)
	if stats := pool.Stats(); stats.MaxOpenConnections != 1 || stats.Idle != 1 {
		t.Fatalf("expected a single reusable connection, got %+v", stats)
	}
	// Replacing a pooled connection must also restore connection-local pragmas.
	pool.SetMaxIdleConns(0)
	checkSQLiteSettings(t, pool, "wal", 2, 5000)
}

func checkSQLiteSettings(t *testing.T, pool *sql.DB, journal string, syncLevel, timeout int) {
	t.Helper()
	var mode string
	if err := pool.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != journal {
		t.Fatalf("journal_mode=%s, want %s, error=%v", mode, journal, err)
	}
	for setting, want := range map[string]int{"synchronous": syncLevel, "busy_timeout": timeout} {
		var got int
		if err := pool.QueryRow("PRAGMA " + setting).Scan(&got); err != nil || got != want {
			t.Fatalf("%s=%d, want %d, error=%v", setting, got, want, err)
		}
	}
}

func TestSQLiteExplicitOptionsAndExistingDatabase(t *testing.T) {
	t.Setenv("NEXUS_SEAT_MODE", "database")
	t.Chdir(t.TempDir())
	const path = "file:dir%20with%20spaces/saved.db"
	open, idle := 3, 0
	db, err := InitDB(global.DBConnectConfig{
		DBType: "sqlite", DBPath: path + "?_pragma=main.JOURNAL_MODE%3Ddelete&_pragma=Synchronous(NORMAL)&_pragma=busy_timeout(0)&_txlock=deferred",
		MaxOpenConns: &open, MaxIdleConns: &idle,
	})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	checkSQLiteSettings(t, pool, "delete", 1, 0)
	if stats := pool.Stats(); stats.MaxOpenConnections != open || stats.Idle != idle {
		t.Fatalf("pool overrides lost: %+v", stats)
	}
	if _, err := pool.Exec("CREATE TABLE saved (v INTEGER)"); err != nil {
		t.Fatal(err)
	}
	first, err := pool.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer first.Rollback()
	// Explicit DEFERRED means merely starting first should not reserve a writer.
	if _, err := pool.Exec("INSERT INTO saved VALUES (7)"); err != nil {
		t.Fatalf("explicit deferred transaction blocked another writer: %v", err)
	}
	if err := first.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}

	// Upgrade an existing DELETE database in place through the regular path.
	db, err = InitDB(global.DBConnectConfig{DBType: "sqlite", DBPath: "dir with spaces/saved.db"})
	if err != nil {
		t.Fatal(err)
	}
	upgraded, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	checkSQLiteSettings(t, upgraded, "wal", 2, 2500)
	var got int
	if err := upgraded.QueryRow("SELECT v FROM saved").Scan(&got); err != nil || got != 7 {
		t.Fatalf("existing data after upgrade: value=%d, error=%v", got, err)
	}
}

func TestSQLiteMemoryKeepsMemoryJournal(t *testing.T) {
	t.Setenv("NEXUS_SEAT_MODE", "memory")
	t.Chdir(t.TempDir())
	for _, path := range []string{":memory:", "file::memory:?cache=shared", "file:nested/test?mode=memory&cache=shared"} {
		t.Run(path, func(t *testing.T) {
			db, err := InitDB(global.DBConnectConfig{DBType: "sqlite", DBPath: path})
			if err != nil {
				t.Fatal(err)
			}
			pool, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			if _, err := pool.Exec("CREATE TABLE session_data (v INTEGER)"); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec("INSERT INTO session_data VALUES (1)"); err != nil {
				t.Fatal(err)
			}
			var mode string
			if err := pool.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "memory" {
				t.Fatalf("memory journal=%q, error=%v", mode, err)
			}
		})
	}
	if files, err := os.ReadDir("."); err != nil || len(files) != 0 {
		t.Fatalf("unexpected on-disk changes: %v, error=%v", files, err)
	}
}
