// Package licensekey handles irreversible, indexed License lookup credentials.
package licensekey

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"gorm.io/gorm"
)

const (
	plugin     = "nexus-license-hmac"
	prefix     = "hmac1:"
	hintOffset = len(prefix) + sha256.Size*2 + 1
)

// The key belongs to a single GORM handle, including its transactions and
// WithContext clones. Different SQLite databases need not share secrets.
type protector struct {
	path string
	key  []byte
}

func (p *protector) Name() string { return plugin }

func (p *protector) digest(value string) string {
	m := hmac.New(sha256.New, p.key)
	_, _ = m.Write([]byte(value))
	return hex.EncodeToString(m.Sum(nil))
}

func (p *protector) storage(raw string) string {
	// Keep only the existing public display suffix. Keys too short to have
	// one are fully masked. The separator preserves legacy LIKE '%1234'.
	return prefix + p.digest("license-key/v1\x00"+raw) + ":" + displayHint(raw)
}

// Storage always hashes client input, even when it resembles a stored digest.
func Storage(db *gorm.DB, raw string) string {
	if p, ok := db.Plugins[plugin].(*protector); ok {
		return p.storage(raw)
	}
	// Unmigrated databases (old fixtures). The server installs the protector
	// before accepting requests. Never accept a digest as a legacy credential.
	if strings.HasPrefix(raw, prefix) {
		return ""
	}
	return raw
}

func displayHint(raw string) string {
	r := []rune(raw)
	if len(r) <= 8 {
		return "****"
	}
	return "****" + string(r[len(r)-4:])
}

func Hint(value string) string {
	if strings.HasPrefix(value, prefix) && len(value) >= hintOffset && strings.HasPrefix(value[hintOffset:], "****") {
		return value[hintOffset:]
	}
	return displayHint(value)
}

// VerifyExisting checks deployment identity before the first schema write.
// Only Enable can migrate an old database or enroll a fresh key.
func VerifyExisting(db *gorm.DB, path string) error {
	key, err := readKey(path)
	if err != nil {
		return errors.New("invalid production License HMAC file")
	}
	var got string
	p := protector{key: key}
	if err := db.Raw("SELECT verifier FROM license_key_protection WHERE id=1").Row().Scan(&got); err != nil ||
		!p.matchesVerifier(got) || !db.Migrator().HasTable("license") {
		return errors.New("production database is uninitialized or has an incorrect License HMAC key")
	}
	return nil
}

func (p *protector) matchesVerifier(got string) bool {
	return hmac.Equal([]byte(got), []byte(p.digest("license-key-verifier/v1")))
}

// Enable migrates a database once. Call after schema setup, before starting
// any request handlers. No plaintext fallback is allowed on startup failure.
func Enable(db *gorm.DB, path string) error {
	if db.Dialector.Name() != "sqlite" {
		return errors.New("License HMAC storage requires SQLite")
	}
	if p, ok := db.Plugins[plugin].(*protector); ok {
		key, err := readKey(path)
		if err != nil || !hmac.Equal(key, p.key) {
			return errors.New("missing or mismatched License HMAC key")
		}
		return nil
	}
	return db.Use(&protector{path: path})
}

func (p *protector) Initialize(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		// Reserve the SQLite writer before reading any migration state.
		if err := tx.Exec("UPDATE license SET id = id WHERE 0").Error; err != nil {
			return err
		}
		if err := tx.Exec("CREATE TABLE IF NOT EXISTS license_key_protection (id INTEGER PRIMARY KEY CHECK (id = 1), verifier TEXT NOT NULL)").Error; err != nil {
			return err
		}
		res := tx.Exec("INSERT OR IGNORE INTO license_key_protection (id, verifier) VALUES (1,'')")
		if res.Error != nil {
			return res.Error
		}
		first := res.RowsAffected == 1
		if first {
			var marked int
			if err := tx.Raw("SELECT EXISTS (SELECT 1 FROM license WHERE license_key GLOB 'hmac1:*')").Scan(&marked).Error; err != nil {
				return err
			}
			if marked != 0 {
				return errors.New("missing License HMAC metadata or reserved key prefix")
			}
		}
		key, err := readKey(p.path)
		if first && errors.Is(err, os.ErrNotExist) {
			if err = createKey(p.path); err == nil {
				key, err = readKey(p.path)
			}
		}
		if err != nil {
			return fmt.Errorf("load License HMAC key: %w", err)
		}
		p.key = key
		if first {
			verify := p.digest("license-key-verifier/v1")
			if err := p.migrate(tx); err != nil {
				return err
			}
			if err := tx.Exec("UPDATE license_key_protection SET verifier=? WHERE id=1", verify).Error; err != nil {
				return err
			}
		} else {
			var got string
			if err := tx.Raw("SELECT verifier FROM license_key_protection WHERE id=1").Scan(&got).Error; err != nil {
				return err
			}
			if !p.matchesVerifier(got) {
				return errors.New("incorrect License HMAC key")
			}
		}
		// Do not let an old binary silently mix plaintext rows into this file.
		for name, event := range map[string]string{"insert": "INSERT", "update": "UPDATE OF license_key"} {
			sql := fmt.Sprintf(`CREATE TRIGGER IF NOT EXISTS guard_license_hmac_%s BEFORE %s ON license
				WHEN substr(NEW.license_key,1,%d) <> '%s' OR substr(NEW.license_key,%d,5) <> ':****'
				BEGIN SELECT RAISE(ABORT,'protected License Key required'); END`, name, event, len(prefix), prefix, hintOffset)
			if err := tx.Exec(sql).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (p *protector) migrate(tx *gorm.DB) error {
	// Include archived rows and never modify timestamps, IDs or entitlements.
	var last *int64
	for {
		var batch []struct {
			ID         int64
			LicenseKey string
		}
		q := tx.Table("license").Select("id", "license_key").Order("id").Limit(256)
		if last != nil {
			q = q.Where("id > ?", *last)
		}
		if err := q.Scan(&batch).Error; err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}
		for _, row := range batch {
			if err := tx.Exec("UPDATE license SET license_key=? WHERE id=?", p.storage(row.LicenseKey), row.ID).Error; err != nil {
				return err
			}
		}
		last = &batch[len(batch)-1].ID
	}
}

func readKey(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != 32 || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return nil, errors.New("expected a private regular file of 32 bytes (chmod 600)")
	}
	key, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("expected a 32-byte License HMAC key")
	}
	return key, nil
}

// Publish a complete, synced file without replacing a concurrent creator.
func createKey(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".license-hmac-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	var key [32]byte
	_, _ = rand.Read(key[:])
	if _, err = f.Write(key[:]); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Link(f.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if runtime.GOOS != "windows" {
		d, err := os.Open(dir)
		if err != nil {
			return err
		}
		defer d.Close()
		return d.Sync()
	}
	return nil
}
