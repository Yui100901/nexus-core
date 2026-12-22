package entity

import (
	"testing"
	"time"
)

func TestProductPatchValidatesChangesAndSuspension(t *testing.T) {
	empty, blank, legacy := "", "  ", ProductStatus(99)
	for _, patch := range []ProductPatch{{}, {Name: &blank}, {Status: &legacy}} {
		if err := patch.Validate(); err == nil {
			t.Errorf("invalid patch accepted: %+v", patch)
		}
	}
	clear := ProductPatch{Description: &empty}
	if clear.Validate() != nil || clear.SuspendsAccess() || legacy.Enabled() {
		t.Fatal("clearing a description must preserve access policy, and unknown statuses must fail closed")
	}
	for _, status := range []ProductStatus{ProductStatusEnabled, ProductStatusDisabled, ProductStatusDeprecated} {
		patch := ProductPatch{Status: &status}
		if err := patch.Validate(); err != nil || patch.SuspendsAccess() != (status != ProductStatusEnabled) {
			t.Fatalf("status %d: suspends=%v, err=%v", status, patch.SuspendsAccess(), err)
		}
	}
}

func TestDueVersionsOrdersInstantsAndRejectsStaleCandidates(t *testing.T) {
	now := time.Date(2026, 2, 3, 4, 0, 0, 0, time.UTC)
	earlier := now.Add(-time.Minute).In(time.FixedZone("east", 8*3600))
	later := now.Add(time.Minute).In(time.FixedZone("west", -8*3600))
	drafts := []Version{
		{ID: 8, ReleaseDate: &now},
		{ID: 7, ReleaseDate: &earlier},
		{ID: 6, ReleaseDate: &now},
		{ID: 5, ReleaseDate: &later},
		{ID: 4, ReleaseDate: &earlier, Status: int(VersionStatusDeprecated)},
		{ID: 3, ReleaseDate: &earlier, Status: int(VersionStatusAvailable)},
		{ID: 2, ReleaseDate: &time.Time{}},
		{ID: 1},
	}
	due := DueVersions(drafts, now)
	if len(due) != 3 || due[0].ID != 7 || due[1].ID != 6 || due[2].ID != 8 {
		t.Fatalf("wrong release order: %+v", due)
	}
	if !due[0].ScheduledFor(earlier.UTC()) || due[0].ScheduledFor(later) {
		t.Fatal("stale schedules must be checked by instant")
	}
	if !due[0].PublishAt(earlier) || due[0].ScheduledFor(earlier) || due[0].PublishAt(later) {
		t.Fatal("the same scheduled release was applied more than once")
	}
}

func TestProductVersionMinimumAndAvailability(t *testing.T) {
	at := time.Date(2026, 2, 3, 4, 0, 0, 0, time.UTC)
	later := at.Add(time.Hour)
	p := Product{VersionList: []Version{
		{ID: 1, VersionCode: "z", ReleaseDate: &at},
		{ID: 2, VersionCode: "a"},
		{ID: 3, VersionCode: "retired", ReleaseDate: &later, Status: int(VersionStatusDeprecated)},
		{ID: 4, VersionCode: "undated", Status: int(VersionStatusAvailable)},
	}}
	for _, id := range []uint{1, 2, 3, 4, 99} {
		if err := p.SetMinSupportedVersion(id); err == nil {
			t.Fatalf("minimum accepted for missing or unavailable version %d", id)
		}
	}
	if err := p.ReleaseVersion(3, later); err == nil {
		t.Fatal("retired version republished")
	}
	for _, id := range []uint{1, 2, 1} {
		if err := p.ReleaseVersion(id, later); err != nil {
			t.Fatal(err)
		}
	}
	if !p.IsMinimumVersion(1) || !p.VersionList[0].ReleaseDate.Equal(at) || !p.CheckVersionSupportedByCode("a") {
		t.Fatal("release changed the original schedule or reset the first minimum")
	}
	if err := p.SetMinSupportedVersion(2); err != nil {
		t.Fatal(err)
	}
	if p.CheckVersionSupportedById(1) || !p.CheckVersionSupportedById(2) || p.CheckVersionSupportedByCode("retired") {
		t.Fatal("support must follow the minimum release time and availability")
	}
}
