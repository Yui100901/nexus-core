package service

import (
	"errors"
	"fmt"
	"testing"
)

// Exercise the driver's actual SQLITE_FULL path without filling the host
// filesystem. The trigger is confined to this test DB, late in the transaction.
func TestSQLiteFullRenewalRecovery(t *testing.T) {
	f := newFlowFixture(t, 1, 1, 24)
	f.register(t, "full-recovery")
	pool, err := f.db.DB()
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := pool.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TABLE test_padding(payload BLOB)")
	exec(`CREATE TRIGGER fill_on_renew BEFORE INSERT ON audit_log WHEN NEW.action='renew'
 BEGIN INSERT INTO test_padding VALUES(zeroblob(1048576)); END`)
	var pages int
	if err := pool.QueryRow("PRAGMA page_count").Scan(&pages); err != nil {
		t.Fatal(err)
	}
	exec(fmt.Sprintf("PRAGMA max_page_count=%d", pages+4))
	cmd := RenewLicenseCommand{ID: f.license.ID, ExtraHours: 3, OperationID: "storage-pressure"}
	err = f.licenseService.RenewLicense(f.ctx, cmd)
	var e interface{ Code() int }
	if !errors.As(err, &e) || e.Code() != 13 {
		t.Fatalf("expected SQLITE_FULL, got %v", err)
	}
	verify := func(n int) {
		t.Helper()
		var hours, renewals, audits int
		if err := pool.QueryRow(`SELECT validity_hours,
 (SELECT count(*) FROM license_renewal WHERE license_id=?),
 (SELECT count(*) FROM audit_log WHERE action='renew' AND resource_id=?)
 FROM license WHERE id=?`, cmd.ID, cmd.ID, cmd.ID).Scan(&hours, &renewals, &audits); err != nil {
			t.Fatal(err)
		}
		if hours != 24+n*3 || renewals != n || audits != n {
			t.Fatalf("inconsistent hours=%d renewals=%d audit=%d", hours, renewals, audits)
		}
	}
	verify(0)
	exec("DROP TRIGGER fill_on_renew")
	exec(fmt.Sprintf("PRAGMA max_page_count=%d", pages+1024))
	for range 2 {
		if err := f.licenseService.RenewLicense(f.ctx, cmd); err != nil {
			t.Fatal(err)
		}
		verify(1)
	}
	var integrity string
	if err := pool.QueryRow("PRAGMA integrity_check").Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatal("SQLite integrity", integrity, err)
	}
}
