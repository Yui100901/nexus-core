package service

import (
	"strings"
	"testing"
	"time"

	"nexus-core/persistence/model"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestSignedHeartbeatIndexedSnapshot(t *testing.T) {
	t.Setenv("NEXUS_SEAT_MODE", "memory")
	f := newFlowFixture(t, 2, 2, 24)
	reg := registerHeartbeatSession(t, f, "a")
	other := registerHeartbeatSession(t, f, "b")
	var reads int
	var stmt string
	var args []any
	requireSeatSuccess(t, f.db.Callback().Query().After("gorm:query").Register("test:signed_snapshot", func(tx *gorm.DB) {
		reads++
		stmt = tx.Statement.SQL.String()
		args = append([]any(nil), tx.Statement.Vars...)
	}))
	capture := func(device, token string) (heartbeatLookup, *heartbeatGrant) {
		t.Helper()
		reads = 0
		lookup, grant, err := readSignedHeartbeat(f.ctx, f.db, f.product.ID, "1.0.0", device, token)
		requireSeatSuccess(t, err)
		if reads != 1 {
			t.Fatalf("snapshot used %d queries", reads)
		}
		return lookup, grant
	}
	lookup, grant := capture("a", reg.SessionToken)
	if !lookup.product.CheckVersionSupportedByCode("1.0.0") || lookup.sessionLicenseID != reg.LicenseID ||
		grant.License.ID != reg.LicenseID || grant.Node.ID != reg.NodeID || grant.Binding.NodeID != reg.NodeID ||
		grant.Binding.LicenseID != reg.LicenseID || grant.Binding.SessionTokenHash != sessionDigest(reg.SessionToken) {
		t.Fatal("inconsistent signed heartbeat snapshot")
	}
	var plan []struct{ Detail string }
	requireSeatSuccess(t, f.db.Raw("EXPLAIN QUERY PLAN "+stmt, args...).Scan(&plan).Error)
	var digest bool
	for _, q := range plan {
		if strings.HasPrefix(q.Detail, "SCAN ") {
			t.Fatalf("unexpected scan %s", q.Detail)
		}
		if strings.Contains(q.Detail, "idx_node_license_binding_session_token_hash") {
			digest = true
		}
	}
	if !digest {
		t.Fatal("session index not used")
	}
	// A live token on the same license does not identify this device.
	_, mismatch := capture("a", other.SessionToken)
	if mismatch.Node.ID != 0 {
		t.Fatal("a second device was resolved with a foreign token")
	}
	requireSeatSuccess(t, f.db.Model(&model.NodeLicenseBinding{}).Where("node_id=?", reg.NodeID).UpdateColumn("session_expires_ns", time.Now().Add(-time.Minute).UnixNano()).Error)
	expired, _ := capture("a", reg.SessionToken)
	if expired.sessionLicenseID != 0 {
		t.Fatal("expired session resolved")
	}
	requireSeatSuccess(t, f.db.Where("node_id=?", other.NodeID).Delete(&model.NodeLicenseBinding{}).Error)
	deleted, _ := capture("b", other.SessionToken)
	if deleted.sessionLicenseID != 0 {
		t.Fatal("deleted binding resolved")
	}
}

func TestHeartbeatSessionWriteRechecksLiveBinding(t *testing.T) {
	for _, change := range []string{"session_token_hash = 'changed'", "session_expires_ns = 1", "status = 0", "deleted_at = CURRENT_TIMESTAMP"} {
		t.Run(strings.Fields(change)[0], func(t *testing.T) {
			f := newFlowFixture(t, 1, 1, 24)
			reg := registerHeartbeatSession(t, f, "a")
			var before model.NodeLicenseBinding
			requireSeatSuccess(t, f.db.Where("node_id=?", reg.NodeID).Take(&before).Error)
			requireSeatSuccess(t, f.db.Exec("UPDATE node_license_binding SET "+change+" WHERE id=?", before.ID).Error)
			if err := refreshAccessSession(f.db, &before, reg.SessionToken, time.Now()); err == nil {
				t.Fatal("invalidated binding accepted")
			}
		})
	}
}

// Compare equivalent reads in a single transaction, with the same fixture.
// Excludes signature, replay claim, writes and commit so only read costs differ.
func BenchmarkHeartbeatSnapshot(b *testing.B) {
	f := newFlowFixture(b, 1, 1, 24)
	f.db.Logger = logger.Default.LogMode(logger.Silent)
	reg := registerHeartbeatSession(b, f, "snapshot")
	tx := f.db.Begin()
	if tx.Error != nil {
		b.Fatal(tx.Error)
	}
	defer tx.Rollback()
	b.Run("separate", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			view, err := lookupHeartbeat(f.ctx, tx, f.product.ID, "1.0.0", reg.SessionToken)
			if err != nil {
				b.Fatal(err)
			}
			grant, err := readHeartbeatGrant(tx, view.sessionLicenseID, "snapshot")
			if err != nil || grant.Node.ID != reg.NodeID {
				b.Fatalf("invalid lookup: %v", err)
			}
		}
	})
	b.Run("combined", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, grant, err := readSignedHeartbeat(f.ctx, tx, f.product.ID, "1.0.0", "snapshot", reg.SessionToken)
			if err != nil || grant.Node.ID != reg.NodeID {
				b.Fatalf("invalid lookup: %v", err)
			}
		}
	})
}
