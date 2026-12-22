package base

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"nexus-core/global"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func InitDB(cfg global.DBConnectConfig) (*gorm.DB, error) {
	db, err := InitDatabase(cfg)
	if err != nil {
		return nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("get database pool: %w", err)
	}
	// SQLite has one writer. Queue on database/sql before competing for the
	// file lock. A pointer distinguishes an omitted limit from an explicit 0.
	if cfg.DBType == "sqlite" {
		one := 1
		if cfg.MaxOpenConns == nil {
			cfg.MaxOpenConns = &one
		}
		if cfg.MaxIdleConns == nil {
			cfg.MaxIdleConns = &one
		}
	}
	if err := ConfigureSQLDB(sqlDB, cfg.MaxOpenConns, cfg.MaxIdleConns, cfg.ConnMaxLifetimeMinutes); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("configure database pool: %w", err)
	}

	return db, nil
}

func ConfigureSQLDB(sqlDB *sql.DB, maxOpenConns, maxIdleConns, connMaxLifetimeMinutes *int) error {
	if maxOpenConns != nil {
		sqlDB.SetMaxOpenConns(*maxOpenConns)
	}
	if maxIdleConns != nil {
		sqlDB.SetMaxIdleConns(*maxIdleConns)
	}
	if connMaxLifetimeMinutes != nil {
		sqlDB.SetConnMaxLifetime(time.Duration(*connMaxLifetimeMinutes) * time.Minute)
	}
	// optional ping to validate connection
	return sqlDB.Ping()
}

func InitDatabase(cfg global.DBConnectConfig) (*gorm.DB, error) {
	switch cfg.DBType {
	case "sqlite":
		return InitDatabaseSqlite(cfg)
	case "mysql":
		return InitDatabaseMysql(cfg)
	case "postgres":
		return InitDatabasePostgres(cfg)
	default:
		return nil, fmt.Errorf("unsupported database type: %s", cfg.DBType)
	}
}

// GORM logs interpolated SQL by default even on record-not-found. Driver
// error messages may also include bound values, so do not log them verbatim.
func openDialect(dialect gorm.Dialector) (*gorm.DB, error) {
	db, err := gorm.Open(dialect, &gorm.Config{Logger: logger.Discard})
	if err != nil {
		// A failed initial ping can still leave an allocated sql.DB.
		if db != nil && db.Config != nil {
			if pool, poolErr := db.DB(); poolErr == nil {
				_ = pool.Close()
			}
		}
		return nil, err
	}
	return db, nil
}

// DSN pragmas run on every connection, including replacements after expiry.
// Recognize both "_pragma=name(value)" and "_pragma=main.name=value".
func defaultPragma(params url.Values, name, value string) {
	for _, pragma := range params["_pragma"] {
		if i := strings.IndexAny(pragma, "=("); i >= 0 {
			pragma = pragma[:i]
		}
		key := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(pragma)), "main.")
		if key == name {
			return
		}
	}
	params.Add("_pragma", name+"("+value+")")
}

func InitDatabaseSqlite(cfg global.DBConnectConfig) (*gorm.DB, error) {
	path, query, _ := strings.Cut(cfg.DBPath, "?")
	params, err := url.ParseQuery(query)
	if err != nil {
		return nil, fmt.Errorf("invalid SQLite options: %w", err)
	}
	filename, uri := strings.CutPrefix(path, "file:")
	if uri {
		filename, err = url.PathUnescape(filename)
		if err != nil {
			return nil, fmt.Errorf("invalid SQLite filename: %w", err)
		}
	}
	fileDB := filename != "" && filename != ":memory:" && params.Get("mode") != "memory"
	writable := fileDB && params.Get("mode") != "ro" && !params.Has("immutable")
	if writable {
		if dir := filepath.Dir(filename); dir != "." {
			if err := os.MkdirAll(dir, 0755); err != nil {
				return nil, fmt.Errorf("create SQLite directory: %w", err)
			}
		}
	}
	shared := global.DatabaseSeatsEnabled()
	// Concurrent registrations can otherwise read the same snapshot and
	// immediately fail the DEFERRED read-to-write upgrade, even with a timeout.
	if (writable || shared) && !params.Has("_txlock") {
		params.Set("_txlock", "immediate")
	}
	if shared {
		defaultPragma(params, "busy_timeout", "2500")
	}
	if writable {
		defaultPragma(params, "journal_mode", "WAL")
		defaultPragma(params, "synchronous", "FULL")
	}
	dsn := path
	if len(params) != 0 {
		dsn += "?" + params.Encode()
	}
	return openDialect(sqlite.Open(dsn))
}

func InitDatabaseMysql(cfg global.DBConnectConfig) (*gorm.DB, error) {
	return openDialect(mysql.Open(cfg.DBPath))
}

func InitDatabasePostgres(cfg global.DBConnectConfig) (*gorm.DB, error) {
	return openDialect(postgres.Open(cfg.DBPath))
}
