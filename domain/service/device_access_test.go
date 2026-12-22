package service

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"nexus-core/global"
	"nexus-core/persistence/model"
	"nexus-core/secureaccess"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// Use a real file and new connection pool to verify that both device proof
// verification and replay protection survive losing all in-process state.
func TestSecureProofRestart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("NEXUS_ACCESS_KEY_DIR", dir)
	prev := global.DB
	defer func() { global.DB = prev }()
	open := func() func() error {
		db, err := gorm.Open(sqlite.Open(filepath.Join(dir, "app.db")))
		if err != nil {
			t.Fatal(err)
		}
		global.DB = db
		conn, err := db.DB()
		if err != nil {
			t.Fatal(err)
		}
		return conn.Close
	}
	closeFirst := open()
	if err := global.DB.AutoMigrate(&model.AccessApplication{}, &model.AccessNonce{}); err != nil {
		t.Fatal(err)
	}
	k, err := secureaccess.NewKeys()
	if err != nil {
		t.Fatal(err)
	}
	profile := k.Profile(7, randomID())
	defer legacyAccess.keyCache.Delete(profile)
	if err := saveKeys(dir, profile.AppKey, k); err != nil {
		t.Fatal(err)
	}
	app := model.AccessApplication{ProductID: 7, AppKey: profile.AppKey, SigningKey: profile.SigningKey, EncryptionKey: profile.EncryptionKey}
	if err := global.DB.Create(&app).Error; err != nil {
		t.Fatal(err)
	}
	signer, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, _, err := secureaccess.SealRequest(profile, signer, secureaccess.Request{Op: "register", Data: json.RawMessage("{}")})
	if err != nil {
		t.Fatal(err)
	}
	ctx, _, err := OpenSecure(t.Context(), profile.AppKey, raw)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	if err := global.DB.Create(&[]model.AccessNonce{{ID: "expired", Expires: now - 1}, {ID: "live", Expires: now + 60}}).Error; err != nil {
		t.Fatal(err)
	}
	old := legacyAccess.cleanupCounter.Swap(0)
	defer legacyAccess.cleanupCounter.Store(old)
	if err := AcceptProof(ctx, 7, "device"); err != nil {
		t.Fatal(err)
	}
	if err := closeFirst(); err != nil {
		t.Fatal(err)
	}
	closeNext := open()
	defer closeNext()
	legacyAccess.keyCache.Delete(profile)
	ctx, _, err = OpenSecure(t.Context(), profile.AppKey, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = AcceptProof(ctx, 7, "device"); err == nil {
		t.Fatal("replayed after reopening SQLite")
	}
	var ids []string
	if err := global.DB.Model(&model.AccessNonce{}).Order("id").Pluck("id", &ids).Error; err != nil || len(ids) != 2 || ids[1] != "live" {
		t.Fatal("wrong cleanup window", err)
	}
	legacyAccess.keyCache.Delete(profile)
	if err := os.Remove(filepath.Join(dir, profile.AppKey+".key")); err != nil {
		t.Fatal(err)
	}
	if _, _, err = OpenSecure(t.Context(), profile.AppKey, raw); err == nil {
		t.Fatal("accepted request without private keys")
	}
	if err := requireAccessPolicy(t.Context(), global.DB, 7); err == nil {
		t.Fatal("missing keys silently enabled legacy access")
	}
}
