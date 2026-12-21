package base

import (
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/global"
	"nexus-core/persistence/model"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

//
// @Author yfy2001
// @Date 2025/7/21 15 26
//

type DBManager struct {
	defaultDBName string
	dbMap         map[string]*gorm.DB
}

var MainDBManager *DBManager

func InitDBManager(cfg *global.DBConfig) *DBManager {
	if cfg == nil {
		panic("database config is nil")
	}
	if len(cfg.ConnectList) == 0 {
		panic("database connect list is empty")
	}

	manager := &DBManager{
		defaultDBName: cfg.DefaultDBName,
		dbMap:         make(map[string]*gorm.DB, len(cfg.ConnectList)),
	}

	for _, connectConfig := range cfg.ConnectList {
		db, err := InitDB(connectConfig)
		if err != nil {
			panic(fmt.Sprintf("failed to initialize database %s: %v", connectConfig.Name, err))
		}
		manager.dbMap[connectConfig.Name] = db
		if manager.defaultDBName == "" {
			manager.defaultDBName = connectConfig.Name
		}
	}

	if _, ok := manager.dbMap[manager.defaultDBName]; !ok {
		panic(fmt.Sprintf("default database %s not found", manager.defaultDBName))
	}

	return manager
}

func (m *DBManager) GetDefaultDB() *gorm.DB {
	if m == nil {
		return nil
	}
	return m.dbMap[m.defaultDBName]
}

func InitDB(cfg global.DBConnectConfig) (*gorm.DB, error) {

	var (
		db  *gorm.DB
		err error
	)

	db, err = InitDatabase(cfg)
	if err != nil {
		return nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("error to get sqlDB: %s", err)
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
	err = ConfigureSQLDB(sqlDB, cfg.MaxOpenConns, cfg.MaxIdleConns, cfg.ConnMaxLifetimeMinutes)
	if err != nil {
		return nil, fmt.Errorf("error to configure db: %s", err)
	}

	return db, nil
}

func AutoMigrate(db *gorm.DB) {
	// 自动迁移模型，确保表存在
	if err := db.AutoMigrate(
		&model.License{},
		&model.LicenseRenewal{},
		&model.LicenseCleanupPreview{},
		&model.LicenseProductScope{},
		&model.LicenseServiceScope{},
		&model.Product{},
		&model.ProductVersion{},
		&model.Node{},
		&model.NodeLicenseBinding{},
		&model.AccessApplication{},
		&model.AccessNonce{},
		&model.AdminOTP{},
		&model.CommonFeature{},
		&model.ControlService{},
		&model.NodeServiceCapability{},
		&model.ControlCommand{},
		&model.ControlCommandLog{},
		&model.AuditLog{},
	); err != nil {
		panic(fmt.Sprintf("failed to automigrate database: %v", err))
	}

	// Older force-offline/restore writes changed status without removing
	// banned_at. Explicit unban cleared it. Repair only those two live states.
	if err := db.Model(&model.Node{}).
		Where("banned_at IS NOT NULL AND status IN ?", []int{entity.NodeStatusNormal, entity.NodeStatusForcedOffline}).
		Updates(map[string]interface{}{"status": entity.NodeStatusBanned, "forced_offline_at": nil, "forced_offline_reason": nil}).Error; err != nil {
		panic(fmt.Sprintf("failed to restore node bans: %v", err))
	}
	// A downgrade committed by an older server can leave too many active
	// leases. Repair them atomically before serving any shared heartbeats.
	if global.DatabaseSeatsEnabled() && db.Dialector.Name() == "sqlite" {
		err := db.Exec(`
			WITH ranked AS (
				SELECT b.id, l.max_concurrent,
					ROW_NUMBER() OVER (PARTITION BY b.license_id ORDER BY b.seat_started_ns, b.node_id) AS position
				FROM node_license_binding b JOIN license l ON l.id = b.license_id
				WHERE b.deleted_at IS NULL AND l.deleted_at IS NULL AND l.max_concurrent > 0
					AND b.status = ? AND b.seat_until_ns > ?
			)
			UPDATE node_license_binding SET seat_until_ns = 0, seat_epoch = seat_epoch + 1
			WHERE id IN (SELECT id FROM ranked WHERE position > max_concurrent)`,
			entity.BindingStatusBound, time.Now().UnixNano()).Error
		if err != nil {
			panic(fmt.Sprintf("failed to reconcile SQLite seats: %v", err))
		}
	}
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
	var (
		db  *gorm.DB
		err error
	)
	switch cfg.DBType {
	case "sqlite":
		db, err = InitDatabaseSqlite(cfg)
	case "mysql":
		db, err = InitDatabaseMysql(cfg)
	case "postgres":
		db, err = InitDatabasePostgres(cfg)
	default:
		return nil, fmt.Errorf("unsupported database type: %s", cfg.DBType)
	}
	return db, err
}

// GORM logs interpolated SQL by default even on record-not-found. Driver
// error messages may also include bound values, so do not log them verbatim.
func databaseConfig() *gorm.Config {
	return &gorm.Config{Logger: logger.Discard}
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
	db, err := gorm.Open(sqlite.Open(dsn), databaseConfig())
	if err != nil {
		fmt.Println("Failed to connect Sqlite!")
		return nil, err
	}
	fmt.Println("Connected to Sqlite!")
	return db, err
}

func InitDatabaseMysql(cfg global.DBConnectConfig) (*gorm.DB, error) {
	// 尝试连接 MySQL
	db, err := gorm.Open(mysql.Open(cfg.DBPath), databaseConfig())
	if err != nil {
		fmt.Println("Failed to connect MySQL!")
		return nil, err
	}
	fmt.Println("Connected to MySQL!")
	return db, err
}

func InitDatabasePostgres(cfg global.DBConnectConfig) (*gorm.DB, error) {
	db, err := gorm.Open(postgres.Open(cfg.DBPath), databaseConfig())
	if err != nil {
		fmt.Println("Failed to connect Postgres!")
		return nil, err
	}
	fmt.Println("Connected to Postgres!")
	return db, err
}
