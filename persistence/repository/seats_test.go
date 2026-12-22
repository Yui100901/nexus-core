package repository

import (
	"slices"
	"testing"
	"time"

	"nexus-core/domain/entity"
	"nexus-core/persistence/model"
)

func TestSeatLeaseOrderAndRefreshFences(t *testing.T) {
	_, db := setupRepositoryTestDB(t)
	store := Use(db)
	now := time.Now()
	until := now.Add(time.Minute)
	expires := now.Add(time.Hour).UnixNano()
	// Both devices refresh. Only the first held an uninterrupted lease.
	rows := []model.NodeLicenseBinding{
		{ProductID: 1, LicenseID: 2, NodeID: 4, Status: int(entity.BindingStatusBound),
			SeatStartedNS: now.Add(-time.Minute).UnixNano(), SeatUntilNS: now.Add(time.Second).UnixNano(),
			SessionTokenHash: "one", SessionExpiresNS: expires},
		{ProductID: 1, LicenseID: 2, NodeID: 3, Status: int(entity.BindingStatusBound),
			SeatStartedNS: now.Add(-time.Hour).UnixNano(), SeatUntilNS: now.UnixNano(),
			SessionTokenHash: "two", SessionExpiresNS: expires},
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	var claim SeatClaim
	for _, row := range rows {
		claim = SeatClaim{BindingID: row.ID, NodeID: row.NodeID, LicenseID: row.LicenseID, ProductID: row.ProductID, Epoch: row.SeatEpoch}
		result, err := store.WriteSeatLease(claim, now, until, row.SessionTokenHash, time.Minute)
		if err != nil || !result.Written || result.SessionExpiresNS != expires {
			t.Fatalf("node %d refresh = %+v, err = %v", row.NodeID, result, err)
		}
	}
	if result, err := store.WriteSeatLease(claim, now, until, "rotated", time.Minute); err != nil || result.Written {
		t.Fatalf("wrong digest write = %+v, err = %v", result, err)
	}
	if same, err := store.HasSeatEnrollment(claim); err != nil || !same {
		t.Fatalf("live enrollment = %v, err = %v", same, err)
	}
	ids, err := store.ExcessSeatIDs(claim.LicenseID, 1, now)
	if err != nil || !slices.Equal(ids, []uint{rows[1].ID}) {
		t.Fatalf("excess seats = %v, err = %v", ids, err)
	}
	if err := store.ReleaseExcessSeats(ids); err != nil {
		t.Fatal(err)
	}
	if same, err := store.HasSeatEnrollment(claim); err != nil || same {
		t.Fatalf("stale enrollment = %v, err = %v", same, err)
	}
	if result, err := store.WriteSeatLease(claim, now, until, "two", time.Minute); err != nil || result.Written {
		t.Fatalf("stale epoch write = %+v, err = %v", result, err)
	}
	if other, err := store.CountOtherSeats(claim.LicenseID, rows[0].ID, now); err != nil || other != 0 {
		t.Fatalf("other seats after reduction = %d, err = %v", other, err)
	}
}
