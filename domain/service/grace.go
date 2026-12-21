package service

import (
	"context"
	"time"

	"nexus-core/secureaccess"
)

// SecureHeartbeatWithGrace applies the operator policy only to a successful,
// authenticated heartbeat. It never changes the seat or session lifetime.
func (s *AccessService) SecureHeartbeatWithGrace(ctx context.Context, device string, product uint, version string, limit time.Duration) (*HeartbeatResult, error) {
	if limit <= 0 || limit > secureaccess.MaxGrace {
		return s.SecureHeartbeat(ctx, device, product, version)
	}
	// Admission will start the seat no earlier than this timestamp. Queue,
	// database and response time cannot buy the client extra offline time.
	start := time.Now().UTC()
	result, err := s.SecureHeartbeat(ctx, device, product, version)
	if err != nil {
		return nil, err
	}
	result.OfflineGrace = heartbeatGrace(result, proofOf(ctx).attestationExpiry, start, time.Now().UTC(), limit)
	return result, nil
}

func heartbeatGrace(r *HeartbeatResult, attestationExpiry, start, now time.Time, limit time.Duration) *secureaccess.Grace {
	if !r.Online || r.SessionExpiresAt == nil || now.Before(start) {
		return nil
	}
	until := start.Add(min(limit, seatTimeout))
	for _, deadline := range []*time.Time{r.SessionExpiresAt, r.ExpiredAt} {
		if deadline != nil && deadline.Before(until) {
			until = deadline.UTC()
		}
	}
	if !attestationExpiry.IsZero() && attestationExpiry.Before(until) {
		until = attestationExpiry.UTC()
	}
	if !now.Before(until) {
		return nil
	}
	return &secureaccess.Grace{IssuedAt: start, Until: until}
}
