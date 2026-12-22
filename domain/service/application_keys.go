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
	"sync/atomic"
	"time"

	"nexus-core/deviceidentity"
	"nexus-core/monitor"
	"nexus-core/persistence/model"
	"nexus-core/persistence/repository"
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
	app, err := repository.Use(db).ProductApplication(product)
	if err != nil {
		return app, WrapInternal("read access policy", err)
	}
	return app, nil
}

// Deprecated: use AccessService.ProductAccessPolicy.
func ProductAccessPolicy(ctx context.Context, product uint) (AccessPolicy, error) {
	return (&AccessService{}).ProductAccessPolicy(ctx, product)
}

func requireApplicationProduct(db *gorm.DB, product uint) error {
	exists, err := repository.Use(db).ProductExists(product)
	if err != nil {
		return WrapInternal("read product", err)
	}
	if !exists {
		return ErrNotFound("product not found")
	}
	return nil
}

func (s *AccessService) ProductAccessPolicy(ctx context.Context, product uint) (AccessPolicy, error) {
	db := s.rt.db().WithContext(ctx)
	if err := requireApplicationProduct(db, product); err != nil {
		return AccessPolicy{}, err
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
func saveKeys(dir, id string, keys secureaccess.Keys) error {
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

// Keep private keys and nonce maintenance local to the owning runtime.
// A new instance must check its own key files even with the same public profile.
type accessState struct {
	policy         deviceidentity.Policy
	dir            string
	keyCache       sync.Map // secureaccess.Profile -> secureaccess.Keys
	cleanupCounter atomic.Uint64
}

func newAccessState() accessState {
	return accessState{dir: keyDir(), policy: deviceidentity.PolicyFromEnv()}
}

var legacyAccess accessState

func (s *AccessService) state() *accessState {
	if s.rt == nil {
		return &legacyAccess
	}
	return &s.rt.accessState
}

func (a *accessState) directory() string {
	if a.dir == "" {
		return keyDir()
	}
	return a.dir
}

// ValidateApplicationKeys checks the actual files, ignoring any earlier
// cache entries. Never try to disable authentication or regenerate lost keys.
func ValidateApplicationKeys(db *gorm.DB) error {
	applications, err := repository.Use(db).Applications()
	if err != nil {
		return errors.New("cannot read production application profiles")
	}
	for _, app := range applications {
		if _, err := readKeys(keyDir(), applicationProfile(app)); err != nil {
			return errors.New("missing or mismatched production application keys")
		}
	}
	return nil
}

func (a *accessState) loadKeys(p secureaccess.Profile) (secureaccess.Keys, error) {
	if v, ok := a.keyCache.Load(p); ok {
		return v.(secureaccess.Keys), nil
	}
	keys, err := readKeys(a.directory(), p)
	if err == nil {
		a.keyCache.Store(p, keys)
	}
	return keys, err
}

func readKeys(dir string, p secureaccess.Profile) (secureaccess.Keys, error) {
	var keys secureaccess.Keys
	if len(p.AppKey) != 32 {
		return keys, secureaccess.ErrInvalid
	}
	if _, err := hex.DecodeString(p.AppKey); err != nil {
		return keys, secureaccess.ErrInvalid
	}
	path := filepath.Join(dir, p.AppKey+".key")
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

// Deprecated: use AccessService.ConfigureAccess.
func ConfigureAccess(ctx context.Context, id uint, action string) (AccessPolicy, error) {
	return (&AccessService{}).ConfigureAccess(ctx, id, action)
}

func (s *AccessService) ConfigureAccess(ctx context.Context, id uint, action string) (AccessPolicy, error) {
	if id == 0 || (action != "enable" && action != "rotate") {
		return AccessPolicy{}, ErrBadRequest("expected enable or rotate")
	}
	keys, err := secureaccess.NewKeys()
	if err != nil {
		return AccessPolicy{}, WrapInternal("create application keys", err)
	}
	profile := keys.Profile(id, randomID())
	var prior secureaccess.Profile
	err = s.rt.releaseAfterCommit(ctx, func(k *monitor.OnlineNodeKey) bool { return k.ProductID == id }, func(tx *gorm.DB) error {
		if err := requireApplicationProduct(tx, id); err != nil {
			return err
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
		store := repository.Use(tx)
		if action == "enable" {
			err = store.CreateApplication(&row)
		} else {
			var rotated bool
			rotated, err = store.RotateApplication(old.AppKey, &row)
			if err == nil && !rotated {
				return ErrConflict("access policy changed")
			}
		}
		if err != nil {
			return WrapInternal("save application profile", err)
		}
		if err := saveKeys(s.state().directory(), profile.AppKey, keys); err != nil {
			return WrapInternal("save application keys", err)
		}
		// Changing trust roots invalidates all previously issued credentials.
		if err := store.ResetApplicationCredentials(id); err != nil {
			return WrapInternal("invalidate application sessions", err)
		}
		return recordAuditLog(ctx, tx, "product", id, "access_"+action, map[string]any{"app_key": profile.AppKey})
	})
	if err != nil {
		return AccessPolicy{}, err
	}
	s.state().keyCache.Delete(prior)
	return AccessPolicy{true, &profile}, nil
}

type DeviceGrant struct {
	Grant     string    `json:"grant"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Deprecated: use AccessService.NewDeviceGrant.
func NewDeviceGrant(ctx context.Context, licenseID uint, code string) (DeviceGrant, error) {
	return (&AccessService{}).NewDeviceGrant(ctx, licenseID, code)
}

func (s *AccessService) NewDeviceGrant(ctx context.Context, licenseID uint, code string) (DeviceGrant, error) {
	if licenseID == 0 || code == "" {
		return DeviceGrant{}, ErrBadRequest("license and device required")
	}
	var nodeID uint
	var grant DeviceGrant
	err := s.rt.changeLicenseSeats(ctx, licenseID, func(k *monitor.OnlineNodeKey) bool { return k.NodeID == nodeID && k.LicenseID == licenseID }, func(tx *gorm.DB) error {
		store := repository.Use(tx)
		b, err := store.BoundDeviceBindingByCode(licenseID, code)
		if repository.IsNotFound(err) {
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
		if err := store.BeginDeviceRecovery(b.ID, sessionDigest(grant.Grant), grant.ExpiresAt.Unix()); err != nil {
			return WrapInternal("invalidate device credentials", err)
		}
		if err := invalidateBindingCommands(tx, b.ID); err != nil {
			return err
		}
		return recordAuditLog(ctx, tx, "license", licenseID, "issue_device_grant", map[string]any{"node_id": nodeID, "binding_id": b.ID})
	})
	if err != nil {
		return DeviceGrant{}, err
	}
	return grant, nil
}
