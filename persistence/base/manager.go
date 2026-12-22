package base

import (
	"errors"
	"fmt"
	"sync"

	"nexus-core/global"

	"gorm.io/gorm"
)

// DBManager owns every connection pool opened from a configuration.
// The map is immutable after OpenDBManager returns.
type DBManager struct {
	defaultDBName string
	dbMap         map[string]*gorm.DB
	closeOnce     sync.Once
	closeErr      error
}

// Deprecated: pass the database returned by DBManager.GetDefaultDB explicitly.
var MainDBManager *DBManager

// databaseError keeps driver text (possibly containing a DSN or bound values)
// out of startup logs while retaining the cause for errors.Is and errors.As.
type databaseError struct {
	operation string
	cause     error
}

func (e *databaseError) Error() string { return e.operation }
func (e *databaseError) Unwrap() error { return e.cause }

// InitDBManager preserves the original panic-on-failure contract.
func InitDBManager(cfg *global.DBConfig) *DBManager {
	manager, err := OpenDBManager(cfg)
	if err != nil {
		panic(err)
	}
	return manager
}

// OpenDBManager validates pool names before creating files. On error it
// releases any pools already opened. On success the caller must call Close.
func OpenDBManager(cfg *global.DBConfig) (*DBManager, error) {
	return openDBManager(cfg, InitDB)
}

func openDBManager(cfg *global.DBConfig, open func(global.DBConnectConfig) (*gorm.DB, error)) (*DBManager, error) {
	if cfg == nil {
		return nil, errors.New("database config is nil")
	}
	if len(cfg.ConnectList) == 0 {
		return nil, errors.New("database connect list is empty")
	}

	m := &DBManager{
		defaultDBName: cfg.DefaultDBName,
		dbMap:         make(map[string]*gorm.DB, len(cfg.ConnectList)),
	}
	for _, conn := range cfg.ConnectList {
		if _, exists := m.dbMap[conn.Name]; exists {
			return nil, fmt.Errorf("duplicate database name %q", conn.Name)
		}
		m.dbMap[conn.Name] = nil
		if m.defaultDBName == "" {
			m.defaultDBName = conn.Name
		}
	}
	if _, ok := m.dbMap[m.defaultDBName]; !ok {
		return nil, fmt.Errorf("default database %q not found", m.defaultDBName)
	}

	for _, conn := range cfg.ConnectList {
		db, err := open(conn)
		if err != nil {
			failure := &databaseError{fmt.Sprintf("failed to initialize database %q", conn.Name), err}
			return nil, errors.Join(failure, m.Close())
		}
		m.dbMap[conn.Name] = db
	}
	return m, nil
}

func (m *DBManager) GetDefaultDB() *gorm.DB {
	if m == nil {
		return nil
	}
	return m.dbMap[m.defaultDBName]
}

// Close releases all pools, even if closing one fails. Concurrent callers
// wait for the same cleanup and receive the same result.
func (m *DBManager) Close() error {
	if m == nil {
		return nil
	}
	m.closeOnce.Do(func() {
		for name, db := range m.dbMap {
			if db == nil {
				continue
			}
			pool, err := db.DB()
			if err == nil {
				err = pool.Close()
			}
			if err != nil {
				failure := &databaseError{fmt.Sprintf("failed to close database %q", name), err}
				m.closeErr = errors.Join(m.closeErr, failure)
			}
		}
	})
	return m.closeErr
}
