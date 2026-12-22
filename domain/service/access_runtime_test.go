package service

import (
	"os"
	"testing"

	"nexus-core/persistence/model"
	"nexus-core/secureaccess"
)

// A restored copy can have the same public application profile as the source.
// The copy must load its own private key and maintain its own replay history.
func TestRuntimeAccessKeysAndReplayIsolation(t *testing.T) {
	t.Setenv("NEXUS_DEVICE_CA_FILE", "")
	requireSeatSuccess(t, os.Unsetenv("NEXUS_DEVICE_CA_FILE"))
	keys, err := secureaccess.NewKeys()
	requireSeatSuccess(t, err)
	profile := keys.Profile(7, randomID())
	open := func(dir string) *Runtime {
		t.Helper()
		t.Setenv("NEXUS_ACCESS_KEY_DIR", dir)
		r := newManagementRuntime(t)
		db := r.db()
		requireSeatSuccess(t, db.Create(&model.AccessApplication{
			ProductID: profile.ProductID, AppKey: profile.AppKey,
			SigningKey: profile.SigningKey, EncryptionKey: profile.EncryptionKey,
		}).Error)
		requireSeatSuccess(t, db.Create(&model.AccessNonce{ID: "expired", Expires: 1}).Error)
		return r
	}
	sourceDir, copyDir := t.TempDir(), t.TempDir()
	requireSeatSuccess(t, saveKeys(sourceDir, profile.AppKey, keys))
	source, restored := open(sourceDir), open(copyDir)
	device, err := secureaccess.NewKeys()
	requireSeatSuccess(t, err)
	raw, _, err := secureaccess.SealCompactRequest(profile, device.Signing, secureaccess.Request{
		Op: "register", Data: []byte("{}"),
	})
	requireSeatSuccess(t, err)

	// Subsequent changes to the process environment must not redirect source.
	t.Setenv("NEXUS_DEVICE_CA_FILE", "")
	original := NewAccessService(source.Licenses(), source.Nodes(), source.Products())
	ctx, _, err := original.OpenSecure(t.Context(), profile.AppKey, raw)
	requireSeatSuccess(t, err)
	requireSeatSuccess(t, original.AcceptProof(ctx, profile.ProductID, "device"))
	foreign := restored.Access()
	assertAppErrorKind(t, foreign.AcceptProof(ctx, profile.ProductID, "device"), ErrorKindForbidden)
	_, err = foreign.Register(ctx, AccessCommand{ProductID: profile.ProductID, DeviceCode: "device"})
	assertAppErrorKind(t, err, ErrorKindForbidden)
	_, err = foreign.Heartbeat(ctx, "device", profile.ProductID, "1.0", "")
	assertAppErrorKind(t, err, ErrorKindForbidden)
	if _, _, err := restored.Access().OpenSecure(t.Context(), profile.AppKey, raw); err == nil {
		t.Fatal("restored service used the source's cached private key")
	}
	requireSeatSuccess(t, saveKeys(copyDir, profile.AppKey, keys))
	ctx, _, err = restored.Access().OpenSecure(t.Context(), profile.AppKey, raw)
	requireSeatSuccess(t, err)
	requireSeatSuccess(t, restored.Access().AcceptProof(ctx, profile.ProductID, "device"))

	// An explicitly empty trust path is an invalid required policy. Later
	// unsetting the variable must not make this runtime accept a bare key.
	restricted := open(copyDir).Access()
	requireSeatSuccess(t, os.Unsetenv("NEXUS_DEVICE_CA_FILE"))
	ctx, _, err = restricted.OpenSecure(t.Context(), profile.AppKey, raw)
	requireSeatSuccess(t, err)
	assertAppErrorKind(t, restricted.AcceptProof(ctx, profile.ProductID, "device"), ErrorKindForbidden)

	for _, r := range []*Runtime{source, restored} {
		access := r.Access()
		ctx, _, err := access.OpenSecure(t.Context(), profile.AppKey, raw)
		requireSeatSuccess(t, err)
		assertAppErrorKind(t, access.AcceptProof(ctx, profile.ProductID, "device"), ErrorKindConflict)
		var count int64
		requireSeatSuccess(t, r.db().Model(&model.AccessNonce{}).Count(&count).Error)
		if count != 1 {
			t.Fatalf("first claim must clean expired nonces in each runtime, got %d entries", count)
		}
	}
}

func TestNewAccessServiceRejectsMixedRuntimes(t *testing.T) {
	first, second := &Runtime{}, &Runtime{}
	defer func() {
		if recover() == nil {
			t.Fatal("combined admission dependencies from distinct runtimes")
		}
	}()
	NewAccessService(first.Licenses(), second.Nodes(), first.Products())
}
