package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"
)

// A reason is part of the protocol. Never use the display message or print
// an arbitrary error body that might echo credentials.
type requestError struct {
	status     int
	reason     string
	retry      bool
	retryAfter time.Duration
}

func (e *requestError) Error() string {
	action := "stop and check access with the operator"
	switch e.reason {
	case "license_expired":
		action = "renew the subscription and confirm access online"
	case "binding_missing", "binding_unbound", "node_not_found":
		action = "check the device binding before registering again"
	case "version_unsupported":
		action = "upgrade to a supported version"
	case "session_invalid", "license_forced_offline":
		action = "authorize a new session before resuming"
	case "node_banned", "product_disabled", "product_deprecated", "license_revoked", "node_forced_offline":
		action = "access denied, contact the operator"
	default:
		if e.retry {
			action = "access paused, try again later"
		}
	}
	return fmt.Sprintf("status=%d: %s", e.status, action)
}

func responseError(resp *http.Response, response commonResponse) error {
	status := resp.StatusCode
	if status == http.StatusOK && response.Code >= 400 {
		status = response.Code
	}
	// Fail closed on unknown 4xx and on contradictions between status and body.
	retry := status == http.StatusRequestTimeout || status == http.StatusTooManyRequests ||
		status == 500 || status == 502 || status == 503 || status == 504
	var retryAfter time.Duration
	switch response.Reason {
	case "", "service_unavailable":
	case "service_overloaded":
		retry = resp.StatusCode == http.StatusServiceUnavailable && response.Code == http.StatusServiceUnavailable
		// The server advertises delay-seconds. Stop if its minimum delay
		// exceeds our retry budget rather than sending an early retry.
		if hint := resp.Header.Get("Retry-After"); hint != "" {
			seconds, err := strconv.ParseUint(hint, 10, 64)
			if err != nil || seconds > uint64(maxHeartbeatBackoff/time.Second) {
				retry = false
			} else {
				retryAfter = time.Duration(seconds) * time.Second
			}
		}
	default:
		retry = false
	}
	if response.Retryable != nil {
		if status == http.StatusConflict && response.Reason == "seat_limit_reached" {
			retry = true
		}
		retry = retry && *response.Retryable
	}
	reason := response.Reason
	if reason == "" {
		reason = "unknown"
	}
	return &requestError{status: status, reason: reason, retry: retry, retryAfter: retryAfter}
}

func waitFor(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

const (
	maxHeartbeatRetries = 5
	maxHeartbeatBackoff = time.Second << (maxHeartbeatRetries - 1)
)

// Keep jitter above the advertised minimum to avoid a synchronized retry wave.
func backoff(attempt int, retryAfter time.Duration) time.Duration {
	limit := time.Second << min(attempt, maxHeartbeatRetries-1)
	low := max(limit/2, retryAfter)
	high := min(2*low, maxHeartbeatBackoff)
	return low + rand.N(high-low+1)
}

// The loop owns this device's heartbeat stream. Never issue overlapping
// retries. A lost response may have refreshed the seat on the server already.
type heartbeatLoop struct {
	interval      time.Duration
	fixedInterval bool // explicit test override
	validUntil    time.Time
	send          func(context.Context) (heartbeatResult, error)
	wait          func(context.Context, time.Duration) error
	onState       func(heartbeatResult)
}

// Local expiry also stops a client asleep between beats or waiting on a network call.
func (h heartbeatLoop) next(ctx context.Context, delay time.Duration) (heartbeatResult, error) {
	if !h.validUntil.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, h.validUntil)
		defer cancel()
	}
	if delay > 0 {
		if err := h.wait(ctx, delay); err != nil {
			return heartbeatResult{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return heartbeatResult{}, err
	}
	beat, err := h.send(ctx)
	if ctx.Err() != nil {
		return heartbeatResult{}, ctx.Err()
	}
	return beat, err
}

func (h heartbeatLoop) run(ctx context.Context, count int) error {
	if h.interval <= 0 {
		return errors.New("invalid heartbeat interval")
	}
	attempt := 0
	var delay time.Duration
	for remaining := count; remaining > 0; {
		beat, err := h.next(ctx, delay)
		delay = h.interval
		if err != nil {
			// A retry keeps the channel alive, not the subscription.
			h.onState(heartbeatResult{})
			var failure *requestError
			if !errors.As(err, &failure) || !failure.retry || attempt >= maxHeartbeatRetries {
				return err
			}
			delay = backoff(attempt, failure.retryAfter)
			attempt++
		} else {
			if !beat.Online {
				h.onState(heartbeatResult{})
				return errors.New("heartbeat did not confirm access")
			}
			h.validUntil = beat.deadline()
			h.onState(beat)
			// The first beat admits the device immediately. Spread the next
			// one over half an interval, then keep the normal cadence.
			if remaining == count && !h.fixedInterval && h.interval > 1 {
				delay = h.interval/2 + rand.N(h.interval/2)
			}
			attempt = 0
			remaining--
		}
	}
	return nil
}
