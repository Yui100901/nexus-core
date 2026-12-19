package main

import (
	"context"
	"errors"
	"time"
)

// A snapshot belongs to a single successful registration. Never persist the
// online decision, or carry a revision across devices or sessions.
type entitlement struct {
	NodeID           uint       `json:"node_id"`
	ProductID        uint       `json:"product_id"`
	LicenseID        uint       `json:"license_id"`
	Version          uint64     `json:"entitlement_version"`
	FeatureMask      *string    `json:"feature_mask"`
	ExpiredAt        *time.Time `json:"expired_at"`
	SessionExpiresAt time.Time  `json:"session_expires_at"`
}

func (e entitlement) deadline() time.Time {
	if e.ExpiredAt != nil && e.ExpiredAt.Before(e.SessionExpiresAt) {
		return *e.ExpiredAt
	}
	return e.SessionExpiresAt
}

func (e entitlement) valid() bool {
	return e.Version != 0 && e.NodeID != 0 && e.ProductID != 0 && e.LicenseID != 0 && e.FeatureMask != nil && e.deadline().After(time.Now())
}

type accessSession struct {
	client                  client
	current                 entitlement
	deviceCode, versionCode string
}

func (s *accessSession) heartbeat(ctx context.Context) (heartbeatResult, error) {
	beat, err := postJSONContext[heartbeatResult](ctx, s.client, "/access/heartbeat", map[string]any{
		"device_code": s.deviceCode, "version_code": s.versionCode, "product_id": s.current.ProductID,
	})
	if err != nil {
		return heartbeatResult{}, err
	}
	next, prev := beat.entitlement, s.current
	if !beat.Online || !next.valid() || next.NodeID != prev.NodeID || next.ProductID != prev.ProductID || next.LicenseID != prev.LicenseID {
		return heartbeatResult{}, errors.New("heartbeat did not confirm this session")
	}
	if next.Version < prev.Version {
		return heartbeatResult{}, errors.New("outdated entitlement snapshot")
	}
	if next.Version == prev.Version {
		// Only the idle deadline may advance without an entitlement change.
		if next.SessionExpiresAt.After(prev.SessionExpiresAt) {
			s.current.SessionExpiresAt = next.SessionExpiresAt
		}
	} else {
		// An explicit empty feature_mask revokes all previously granted features.
		s.current = next
	}
	beat.entitlement = s.current
	return beat, nil
}
