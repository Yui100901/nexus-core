package entity

import (
	"slices"
	"testing"
)

func TestControlResultSources(t *testing.T) {
	receipts := []ControlCommandStatus{ControlCommandSent, ControlCommandRunning}
	for _, tc := range []struct {
		target           ControlCommandStatus
		device, dispatch []ControlCommandStatus
	}{
		{ControlCommandPending, nil, nil},
		{ControlCommandSent, nil, nil},
		{ControlCommandRunning, receipts, nil},
		{ControlCommandSucceeded, receipts, nil},
		{ControlCommandFailed, receipts, []ControlCommandStatus{ControlCommandSent}},
		{ControlCommandTimeout, receipts, nil},
		{ControlCommandInvalidated, nil, nil},
		{ControlCommandStatus(100), nil, nil},
	} {
		if got := tc.target.ResultSources(false); !slices.Equal(got, tc.device) {
			t.Errorf("device result %d permits %v, want %v", tc.target, got, tc.device)
		}
		if got := tc.target.ResultSources(true); !slices.Equal(got, tc.dispatch) {
			t.Errorf("dispatch failure %d permits %v, want %v", tc.target, got, tc.dispatch)
		}
	}
}

func TestControlStatusValues(t *testing.T) {
	if !ServiceStatusEnabled.Valid() || !ServiceStatusDisabled.Valid() || ServiceStatus(0).Valid() || ServiceStatus(3).Valid() {
		t.Fatal("invalid control service status validation")
	}
	// Changing the slice used to build one query must not affect other requests.
	first := InFlightControlStatuses()
	first[0] = ControlCommandSucceeded
	if got := InFlightControlStatuses(); !slices.Equal(got, []ControlCommandStatus{ControlCommandPending, ControlCommandSent, ControlCommandRunning}) {
		t.Fatalf("in-flight command states changed: %v", got)
	}
}
