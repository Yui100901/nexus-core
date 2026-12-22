package entity

import "testing"

func TestNodeTransitionPolicy(t *testing.T) {
	rules := map[NodeAction]map[int]int{
		BanNode:           {NodeStatusNormal: NodeStatusBanned, NodeStatusOffline: NodeStatusBanned, NodeStatusForcedOffline: NodeStatusBanned},
		UnbanNode:         {NodeStatusBanned: NodeStatusNormal},
		ForceNodeOffline:  {NodeStatusNormal: NodeStatusForcedOffline, NodeStatusOffline: NodeStatusForcedOffline},
		RestoreNodeOnline: {NodeStatusForcedOffline: NodeStatusNormal},
		"unknown":         {},
	}
	for action, targets := range rules {
		for _, status := range []int{NodeStatusNormal, NodeStatusOffline, NodeStatusForcedOffline, NodeStatusBanned, -1} {
			node := Node{Status: status}
			change, ok := node.Transition(action)
			expected, allowed := targets[status]
			if ok != allowed || node.Status != status {
				t.Errorf("status %d action %s: allowed=%v, node=%+v", status, action, ok, node)
			}
			if !allowed {
				continue
			}
			revoke := action == BanNode || action == ForceNodeOffline
			if change.From() != status || change.To() != expected || change.InvalidatesAccess() != revoke {
				t.Errorf("status %d action %s: unexpected transition %+v", status, action, change)
			}
		}
	}
}

func TestBindingEnrollmentPlan(t *testing.T) {
	for _, tc := range []struct {
		id       uint
		status   BindingStatus
		archived bool
		plan     BindingPlan
	}{
		{0, BindingStatusUnbound, false, InsertBinding},
		{1, BindingStatusBound, false, KeepBinding},
		{1, BindingStatusUnbound, false, Rebind},
		{1, BindingStatusUnbound, true, RestoreArchivedBinding},
		{1, BindingStatusBound, true, RestoreArchivedBinding},
	} {
		pair := NodeLicenseBinding{ID: tc.id, Status: tc.status}
		if got := pair.PlanEnrollment(tc.archived); got != tc.plan {
			t.Errorf("pair %+v archived=%t: got %d, want %d", pair, tc.archived, got, tc.plan)
		}
	}
}
