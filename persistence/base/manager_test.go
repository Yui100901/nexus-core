package base

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nexus-core/global"

	"gorm.io/gorm"
)

func TestOpenDBManagerValidatesBeforeOpening(t *testing.T) {
	path := filepath.Join(t.TempDir(), "must-not-exist.db")
	first := global.DBConnectConfig{Name: "primary", DBType: "sqlite", DBPath: path}
	for _, tc := range []struct {
		name string
		cfg  *global.DBConfig
		want string
	}{
		{"nil", nil, "nil"},
		{"empty", &global.DBConfig{}, "empty"},
		{"duplicate", &global.DBConfig{ConnectList: []global.DBConnectConfig{first, first}}, "duplicate database name"},
		{"unknown default", &global.DBConfig{DefaultDBName: "missing", ConnectList: []global.DBConnectConfig{first}}, "not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := OpenDBManager(tc.cfg)
			if m != nil || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("manager=%v err=%v", m, err)
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid config touched database path: %v", err)
			}
		})
	}
}

func TestOpenDBManagerRollsBackPartialStartup(t *testing.T) {
	cfg := &global.DBConfig{ConnectList: []global.DBConnectConfig{
		{Name: "first", DBType: "sqlite", DBPath: ":memory:"},
		{Name: "second"},
	}}
	sentinel := errors.New("driver error containing a private DSN")
	var first *gorm.DB
	m, err := openDBManager(cfg, func(conn global.DBConnectConfig) (*gorm.DB, error) {
		if conn.Name == "second" {
			return nil, sentinel
		}
		db, err := InitDB(conn)
		first = db
		return db, err
	})
	if m != nil || first == nil || !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "second") || strings.Contains(err.Error(), "private DSN") {
		t.Fatalf("unexpected initialization result: %v, %v", m, err)
	}
	pool, err := first.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Ping(); err == nil {
		t.Fatal("first pool survived failed startup")
	}
}

func TestDBManagerClosesAllPoolsConcurrently(t *testing.T) {
	m, err := OpenDBManager(&global.DBConfig{DefaultDBName: "second", ConnectList: []global.DBConnectConfig{
		{Name: "first", DBType: "sqlite", DBPath: ":memory:"},
		{Name: "second", DBType: "sqlite", DBPath: ":memory:"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if m.GetDefaultDB() != m.dbMap["second"] {
		t.Fatal("wrong default pool")
	}
	results := make(chan error, 8)
	for range cap(results) {
		go func() { results <- m.Close() }()
	}
	for range cap(results) {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	for name, db := range m.dbMap {
		pool, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		if err := pool.Ping(); err == nil {
			t.Fatalf("pool %q still open", name)
		}
	}
}

func TestMigrateReturnsFailure(t *testing.T) {
	if err := Migrate(nil); err == nil {
		t.Fatal("nil database accepted")
	}
	m, err := OpenDBManager(&global.DBConfig{ConnectList: []global.DBConnectConfig{{Name: "db", DBType: "sqlite", DBPath: ":memory:"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	db := m.GetDefaultDB()
	if err := db.Exec("PRAGMA query_only=ON").Error; err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err == nil || errors.Unwrap(err) == nil {
		t.Fatalf("missing migration failure: %v", err)
	}
	if err := db.Exec("PRAGMA query_only=OFF").Error; err != nil {
		t.Fatal(err)
	}
	if err := Migrate(db); err != nil {
		t.Fatal(err)
	}
}
