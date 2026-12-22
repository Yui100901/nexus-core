package service

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
	"nexus-core/secureaccess"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func signedRegistration(t testing.TB, f *flowFixture, req secureaccess.Request) (context.Context, AccessCommand) {
	t.Helper()
	t.Setenv("NEXUS_ACCESS_KEY_DIR", t.TempDir())
	policy, err := ConfigureAccess(f.ctx, f.product.ID, "enable")
	if err != nil {
		t.Fatal(err)
	}
	profile := *policy.Profile
	t.Cleanup(func() { legacyAccess.keyCache.Delete(profile) })
	signer, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cmd := AccessCommand{ProductID: f.product.ID, VersionCode: "1.0.0", DeviceCode: "new", LicenseKey: f.license.LicenseKey, RequestSession: true}
	req.Data, err = json.Marshal(map[string]any{
		"product_id": cmd.ProductID, "version_code": cmd.VersionCode, "device_code": cmd.DeviceCode,
		"license_key": cmd.LicenseKey, "request_session": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	frame, _, err := secureaccess.SealCompactRequest(profile, signer, req)
	if err != nil {
		t.Fatal(err)
	}
	ctx, _, err := OpenSecure(f.ctx, profile.AppKey, frame)
	if err != nil {
		t.Fatal(err)
	}
	if err := AcceptProof(ctx, cmd.ProductID, cmd.DeviceCode); err != nil {
		t.Fatal(err)
	}
	return ctx, cmd
}

func TestFirstRegistrationWritesCredentialsOnce(t *testing.T) {
	t.Setenv("NEXUS_CONTROL_ENABLED", "false")
	for _, op := range []string{"register", "activate"} {
		t.Run(op, func(t *testing.T) {
			f := newFlowFixture(t, 1, 1, 24)
			versions := make([]model.ProductVersion, 200)
			for i := range versions {
				versions[i] = model.ProductVersion{ProductID: f.product.ID, VersionCode: fmt.Sprintf("other-%d", i)}
			}
			requireSeatSuccess(t, f.db.CreateInBatches(&versions, 40).Error)
			ctx, cmd := signedRegistration(t, f, secureaccess.Request{Op: op})

			var reads, inserts, updates int
			var rows int64
			requireSeatSuccess(t, f.db.Callback().Query().After("gorm:query").Register("test:registration_reads", func(tx *gorm.DB) {
				reads++
				rows += tx.RowsAffected
			}))
			requireSeatSuccess(t, f.db.Callback().Create().After("gorm:create").Register("test:binding_inserts", func(tx *gorm.DB) {
				if tx.Statement.Table == "node_license_binding" {
					inserts++
				}
			}))
			requireSeatSuccess(t, f.db.Callback().Update().After("gorm:update").Register("test:binding_updates", func(tx *gorm.DB) {
				if tx.Statement.Table == "node_license_binding" {
					updates++
				}
			}))
			r, err := f.accessService.Register(ctx, cmd)
			requireSeatSuccess(t, err)
			if reads > 4 || rows > 4 || inserts != 1 || updates != 0 {
				t.Fatalf("reads=%d rows=%d binding inserts=%d updates=%d", reads, rows, inserts, updates)
			}
			if !r.BindingEstablished || r.CurrentNodeCount != 1 || r.LicenseStatus != int(entity.StatusActive) || r.SessionToken == "" || r.SessionExpiresAt == nil {
				t.Fatal("incomplete registration")
			}
			cert, err := secureaccess.VerifyCertificate(proofOf(ctx).profile, r.DeviceCertificate)
			requireSeatSuccess(t, err)
			var b model.NodeLicenseBinding
			requireSeatSuccess(t, f.db.Where("node_id=? AND license_id=?", r.NodeID, r.LicenseID).Take(&b).Error)
			if b.DeviceSerial != cert.Serial || b.DevicePublic != cert.DevicePublic ||
				b.SessionTokenHash != sessionDigest(r.SessionToken) || b.SessionExpiresNS != r.SessionExpiresAt.UnixNano() ||
				b.LicenseForcedOffline {
				t.Fatal("stored credentials do not match the signed enrollment")
			}
			f.checkSeats(t, 0)
		})
	}
}

func TestFirstRegistrationRollbackRetainsReplayClaim(t *testing.T) {
	for _, reason := range []string{"invalid grant", "rotation", "audit"} {
		t.Run(reason, func(t *testing.T) {
			f := newFlowFixture(t, 1, 1, 24)
			req := secureaccess.Request{Op: "activate"}
			if reason == "invalid grant" {
				req.Grant = "grant_" + randomID()
			}
			ctx, cmd := signedRegistration(t, f, req)
			want := ErrorKindForbidden
			switch reason {
			case "rotation":
				_, err := ConfigureAccess(f.ctx, cmd.ProductID, "rotate")
				requireSeatSuccess(t, err)
			case "audit":
				want = ErrorKindInternal
				requireSeatSuccess(t, f.db.Callback().Create().Before("gorm:create").Register("test:fail_registration", func(tx *gorm.DB) {
					if a, ok := tx.Statement.Dest.(*model.AuditLog); ok && a.Action == "register" {
						tx.AddError(errors.New("audit failed"))
					}
				}))
			}
			result, err := f.accessService.Register(ctx, cmd)
			assertAppErrorKind(t, err, want)
			if result != nil {
				t.Fatal("returned uncommitted credentials")
			}
			assertAppErrorKind(t, AcceptProof(ctx, cmd.ProductID, cmd.DeviceCode), ErrorKindConflict)
			f.checkBindingCount(t, 0)
			var license model.License
			requireSeatSuccess(t, f.db.First(&license, f.license.ID).Error)
			var nodes int64
			requireSeatSuccess(t, f.db.Unscoped().Model(&model.Node{}).Count(&nodes).Error)
			if nodes != 0 || license.ActivatedAt != nil || license.Status != int(entity.StatusInactive) {
				t.Fatal("failed admission persisted a node or activated the grant")
			}
			f.checkSeats(t, 0)
		})
	}
}

// Each iteration activates an unused license and signs a fresh certificate.
// Reuse an already verified proof fixture for the business layer only.
// The security-benchmark driver uses a fresh signed request per device.
func BenchmarkFirstRegistration(b *testing.B) {
	b.Setenv("NEXUS_CONTROL_ENABLED", "false")
	f := newFlowFixture(b, 1, 1, 24)
	f.db.Logger = logger.Default.LogMode(logger.Silent)
	ctx, cmd := signedRegistration(b, f, secureaccess.Request{Op: "register"})
	commands := make([]AccessCommand, 0, b.N)
	for len(commands) < b.N {
		licenses, err := f.licenseService.BatchCreateLicenses(f.ctx, BatchCreateLicenseCommand{
			ProductID: cmd.ProductID, ValidityHours: 24, MaxNodes: 1, MaxConcurrent: 1, Count: min(150, b.N-len(commands)),
		})
		if err != nil {
			b.Fatal(err)
		}
		for _, license := range licenses {
			cmd.LicenseKey = license.LicenseKey
			cmd.DeviceCode = fmt.Sprintf("new-%d", license.ID)
			commands = append(commands, cmd)
		}
	}
	var reads, updates int
	if err := f.db.Callback().Query().After("gorm:query").Register("bench:reads", func(*gorm.DB) { reads++ }); err != nil {
		b.Fatal(err)
	}
	if err := f.db.Callback().Update().After("gorm:update").Register("bench:updates", func(*gorm.DB) { updates++ }); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for _, cmd := range commands {
		if _, err := f.accessService.Register(ctx, cmd); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(reads)/float64(b.N), "selects/op")
	b.ReportMetric(float64(updates)/float64(b.N), "updates/op")
}
