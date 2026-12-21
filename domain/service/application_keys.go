package service

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/global"
	"nexus-core/monitor"
	"nexus-core/persistence/model"
	"nexus-core/secureaccess"

	"gorm.io/gorm"
)

type AccessPolicy struct {
	Enabled bool                  `json:"enabled"`
	Profile *secureaccess.Profile `json:"profile,omitempty"`
}

func applicationProfile(app model.AccessApplication) secureaccess.Profile {
	return secureaccess.Profile{ProductID: app.ProductID, AppKey: app.AppKey, SigningKey: app.SigningKey, EncryptionKey: app.EncryptionKey}
}

func application(db *gorm.DB, product uint) (model.AccessApplication, error) {
	var app model.AccessApplication
	err := db.Where("product_id = ?", product).Limit(1).Find(&app).Error
	if err != nil {
		return app, WrapInternal("read access policy", err)
	}
	return app, nil
}

func ProductAccessPolicy(ctx context.Context, product uint) (AccessPolicy, error) {
	db := global.DB.WithContext(ctx)
	var row model.Product
	if err := db.Select("id").Take(&row, product).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return AccessPolicy{}, ErrNotFound("product not found")
		}
		return AccessPolicy{}, WrapInternal("read product", err)
	}
	app, err := application(db, product)
	if err != nil || app.ProductID == 0 {
		return AccessPolicy{}, err
	}
	p := applicationProfile(app)
	return AccessPolicy{true, &p}, nil
}

func keyDir() string {
	if dir := os.Getenv("NEXUS_ACCESS_KEY_DIR"); dir != "" {
		return dir
	}
	return "data/access-keys"
}

func randomID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// A file is immutable and addressed by a fresh random AppKey. Write and sync
// before committing the matching public profile. Keep old keys for DB restores.
func saveKeys(id string, keys secureaccess.Keys) error {
	dir := keyDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	sign, err := x509.MarshalECPrivateKey(keys.Signing)
	if err != nil {
		return err
	}
	enc, err := x509.MarshalECPrivateKey(keys.Encryption)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, id+".key"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode([2][]byte{sign, enc})
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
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

var keyCache sync.Map // trusted public profile -> immutable in-process private keys

// ValidateApplicationKeys checks the actual files, ignoring any earlier
// cache entries. Never try to disable authentication or regenerate lost keys.
func ValidateApplicationKeys(db *gorm.DB) error {
	var applications []model.AccessApplication
	if err := db.Find(&applications).Error; err != nil {
		return errors.New("cannot read production application profiles")
	}
	for _, app := range applications {
		if _, err := readKeys(applicationProfile(app)); err != nil {
			return errors.New("missing or mismatched production application keys")
		}
	}
	return nil
}

func loadKeys(p secureaccess.Profile) (secureaccess.Keys, error) {
	if v, ok := keyCache.Load(p); ok {
		return v.(secureaccess.Keys), nil
	}
	keys, err := readKeys(p)
	if err == nil {
		keyCache.Store(p, keys)
	}
	return keys, err
}

func readKeys(p secureaccess.Profile) (secureaccess.Keys, error) {
	var keys secureaccess.Keys
	if len(p.AppKey) != 32 {
		return keys, secureaccess.ErrInvalid
	}
	if _, err := hex.DecodeString(p.AppKey); err != nil {
		return keys, secureaccess.ErrInvalid
	}
	path := filepath.Join(keyDir(), p.AppKey+".key")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return keys, secureaccess.ErrInvalid
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return keys, err
	}
	var pair [2][]byte
	if err = json.Unmarshal(raw, &pair); err != nil {
		return keys, err
	}
	if keys.Signing, err = x509.ParseECPrivateKey(pair[0]); err != nil {
		return keys, err
	}
	if keys.Encryption, err = x509.ParseECPrivateKey(pair[1]); err != nil {
		return keys, err
	}
	if keys.Profile(p.ProductID, p.AppKey) != p {
		return secureaccess.Keys{}, secureaccess.ErrInvalid
	}
	return keys, nil
}

func ConfigureAccess(ctx context.Context, id uint, action string) (AccessPolicy, error) {
	if id == 0 || (action != "enable" && action != "rotate") {
		return AccessPolicy{}, ErrBadRequest("expected enable or rotate")
	}
	keys, err := secureaccess.NewKeys()
	if err != nil {
		return AccessPolicy{}, WrapInternal("create application keys", err)
	}
	profile := keys.Profile(id, randomID())
	var prior secureaccess.Profile
	err = releaseAfterCommit(ctx, func(k *monitor.OnlineNodeKey) bool { return k.ProductID == id }, func(tx *gorm.DB) error {
		var product model.Product
		if err := tx.Select("id").Take(&product, id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound("product not found")
			}
			return WrapInternal("read product", err)
		}
		old, err := application(tx, id)
		if err != nil {
			return err
		}
		if (old.ProductID != 0) != (action == "rotate") {
			return ErrConflict("access policy changed")
		}
		prior = applicationProfile(old)
		row := model.AccessApplication{ProductID: id, AppKey: profile.AppKey, SigningKey: profile.SigningKey, EncryptionKey: profile.EncryptionKey}
		if action == "enable" {
			err = tx.Create(&row).Error
		} else {
			r := tx.Model(&model.AccessApplication{}).Where("product_id=? AND app_key=?", id, old.AppKey).Updates(&row)
			if r.Error == nil && r.RowsAffected != 1 {
				return ErrConflict("access policy changed")
			}
			err = r.Error
		}
		if err != nil {
			return WrapInternal("save application profile", err)
		}
		if err := saveKeys(profile.AppKey, keys); err != nil {
			return WrapInternal("save application keys", err)
		}
		// Changing trust roots invalidates all previously issued credentials.
		if err := tx.Model(&model.NodeLicenseBinding{}).Where("product_id = ?", id).
			UpdateColumns(map[string]any{"control_token_hash": "", "session_token_hash": "", "session_expires_ns": 0,
				"seat_until_ns": 0, "seat_epoch": gorm.Expr("seat_epoch+1"), "recovery_hash": "", "recovery_until": 0}).Error; err != nil {
			return WrapInternal("invalidate application sessions", err)
		}
		return recordAuditLog(ctx, tx, "product", id, "access_"+action, map[string]any{"app_key": profile.AppKey})
	})
	if err != nil {
		return AccessPolicy{}, err
	}
	keyCache.Delete(prior)
	return AccessPolicy{true, &profile}, nil
}

type DeviceGrant struct {
	Grant     string    `json:"grant"`
	ExpiresAt time.Time `json:"expires_at"`
}

func NewDeviceGrant(ctx context.Context, licenseID uint, code string) (DeviceGrant, error) {
	if licenseID == 0 || code == "" {
		return DeviceGrant{}, ErrBadRequest("license and device required")
	}
	var nodeID uint
	var grant DeviceGrant
	err := changeLicenseSeats(ctx, licenseID, func(k *monitor.OnlineNodeKey) bool { return k.NodeID == nodeID && k.LicenseID == licenseID }, func(tx *gorm.DB) error {
		var b model.NodeLicenseBinding
		err := tx.Joins("JOIN node n ON n.id=node_license_binding.node_id AND n.deleted_at IS NULL").
			Where("node_license_binding.license_id=? AND n.device_code=? AND node_license_binding.status=?", licenseID, code, entity.BindingStatusBound).Take(&b).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound("active binding not found")
		}
		if err != nil {
			return WrapInternal("find device binding", err)
		}
		app, err := application(tx, b.ProductID)
		if err != nil {
			return err
		}
		if app.ProductID == 0 {
			return ErrConflict("enable secure access first")
		}
		nodeID = b.NodeID
		grant = DeviceGrant{Grant: "grant_" + randomID(), ExpiresAt: time.Now().UTC().Add(10 * time.Minute)}
		err = tx.Model(&b).UpdateColumns(map[string]any{
			"recovery_hash": sessionDigest(grant.Grant), "recovery_until": grant.ExpiresAt.Unix(),
			"device_serial": "", "license_forced_offline": true, "session_token_hash": "", "session_expires_ns": 0,
			"control_token_hash": "", "seat_until_ns": 0, "seat_epoch": gorm.Expr("seat_epoch+1"),
		}).Error
		if err != nil {
			return WrapInternal("invalidate device credentials", err)
		}
		if err := invalidateControlCommands(tx, "binding_id = ?", b.ID); err != nil {
			return err
		}
		return recordAuditLog(ctx, tx, "license", licenseID, "issue_device_grant", map[string]any{"node_id": nodeID, "binding_id": b.ID})
	})
	if err != nil {
		return DeviceGrant{}, err
	}
	return grant, nil
}
