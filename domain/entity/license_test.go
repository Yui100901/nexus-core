package entity

import (
	"strings"
	"testing"
	"time"
)

func TestLicenseStatusAndLeaseBoundary(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 123, time.UTC)
	past, future := now.Add(-time.Nanosecond), now.Add(time.Nanosecond)
	for _, tc := range []struct {
		status  LicenseStatus
		expires *time.Time
		want    LicenseStatus
		ended   bool
	}{
		{StatusInactive, &past, StatusInactive, true},
		{StatusRevoked, &future, StatusRevoked, false},
		{StatusActive, &past, StatusExpired, true},
		{StatusActive, &now, StatusActive, true},
		{StatusExpired, &future, StatusActive, false},
		{StatusExpired, nil, StatusActive, false},
		{LicenseStatus(99), nil, StatusInactive, false},
	} {
		license := License{Status: tc.status, ExpiredAt: tc.expires}
		got, ended := license.CalculateStatus(now), license.LeaseEnded(now)
		if got != tc.want || ended != tc.ended {
			t.Errorf("state %d at expiry %v: status=%d, lease ended=%t, want %d/%t", tc.status, tc.expires, got, ended, tc.want, tc.ended)
		}
	}
}

func TestLicenseLifecycleWithFixedClock(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	license := License{ValidityHours: 2}
	license.Revoke()
	license.Renew(now, 3)
	if license.ValidityHours != 2 || !license.Restore(now) || license.Status != StatusInactive {
		t.Fatal("cannot extend or activate a revoked unused grant")
	}
	license.Renew(now, 1)
	if license.ValidityHours != 3 || license.ActivatedAt != nil || license.ExpiredAt != nil {
		t.Fatal("unused grant renewal must only change validity")
	}
	if !license.Activate(now) || license.Activate(now.Add(time.Hour)) || !license.ExpiredAt.Equal(now.Add(3*time.Hour)) {
		t.Fatal("only the first activation starts the grant")
	}
	license.Renew(now.Add(time.Hour), 2)
	if !license.ExpiredAt.Equal(now.Add(5 * time.Hour)) {
		t.Fatal("active renewal should extend the existing deadline")
	}
	license.Revoke()
	if !license.Restore(now.Add(time.Hour)) || license.Status != StatusActive || license.Restore(now) {
		t.Fatal("restore must only transition a revoked license")
	}
	later := now.Add(10 * time.Hour)
	license.Revoke()
	if !license.Restore(later) || license.Status != StatusExpired {
		t.Fatal("restoring after expiry must not extend validity")
	}
	license.Renew(later, 2)
	if license.Status != StatusActive || !license.ExpiredAt.Equal(later.Add(2*time.Hour)) || !license.ActivatedAt.Equal(now) {
		t.Fatal("renewing after expiry should restart at renewal with original activation preserved")
	}
	license.Renew(later, -10)
	if license.Status != StatusExpired || license.ValidityHours != 0 {
		t.Fatal("shortening must allow immediate expiry and clamp validity to zero")
	}
}

func TestLicenseIssueAndPatchRules(t *testing.T) {
	for _, tc := range []struct {
		mask  string
		valid bool
	}{
		{"", true}, {strings.Repeat("权", 255), true}, {strings.Repeat("权", 256), false},
		{" extra", false}, {"broken\uFFFD", false}, {"line\nfeed", false},
	} {
		license := License{ProductID: 1, ValidityHours: 1, FeatureMask: tc.mask}
		patch := LicensePatch{FeatureMask: &tc.mask}
		if (license.ValidateForIssue() == nil) != tc.valid || (patch.Validate() == nil) != tc.valid {
			t.Errorf("issue and patch should agree for %q, valid=%v", tc.mask, tc.valid)
		}
	}
	negative, zero, note := -1, 0, "private"
	for _, p := range []LicensePatch{{}, {MaxNodes: &negative}, {MaxConcurrent: &negative}, {Remark: &note, ClearRemark: true}} {
		if p.Validate() == nil {
			t.Error("invalid license patch accepted")
		}
	}
	if err := (LicensePatch{MaxNodes: &zero, MaxConcurrent: &zero, ClearRemark: true}).Validate(); err != nil {
		t.Fatalf("explicit zero quotas and remark removal are valid: %v", err)
	}
}
