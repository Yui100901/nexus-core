package secureclient

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"nexus-core/secureaccess"
)

type stream struct {
	update func(Status)
	last   Status
	hard   time.Time
}

func (h *stream) publish(s Status) {
	h.last = s
	h.update(s)
}

func (h *stream) interrupt(prior Status, sent time.Time, transient *retry) {
	// Never preserve an allowance after any denial, even a retryable
	// one. Only a transport outage can use the last signed window.
	now := time.Now()
	if remaining := prior.window.Remaining(now); transient.network && !sent.IsZero() && sent.Before(prior.until) && remaining > 0 {
		prior.Offline = true
		prior.until = now.Add(remaining)
		h.publish(prior)
	} else {
		h.publish(Status{})
	}
}

func (c client) heartbeats(ctx context.Context, dir string, s state, cert secureaccess.Certificate, watch bool, grace time.Duration, update func(Status)) error {
	h := stream{update: update, hard: s.SessionExpires}
	// Older session files omitted the interval.
	if s.Interval == 0 {
		s.Interval = 60
	}
	if s.Interval < 1 || s.Interval > 60 {
		return errors.New("unsupported heartbeat interval")
	}
	interval := time.Duration(s.Interval) * time.Second
	var delay time.Duration
	failures := 0
	first := true
	for {
		// A full read timeout can outlast the online confirmation. Keep the
		// preceding signed window privately for this request only, even if
		// the online timer publishes a suspension while the read is blocked.
		prior := h.last
		sent, r, err := h.next(ctx, delay, func() (reply, error) { return c.send("heartbeat", s) })
		if err != nil {
			var transient *retry
			if !watch || !errors.As(err, &transient) || failures >= maxRetries {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			h.interrupt(prior, sent, transient)
			delay = transient.delay(failures)
			failures++
			continue
		}
		if err := confirm(dir, &s, cert, r); err != nil {
			return err
		}
		d := r.Data
		h.hard = d.SessionExpires
		if d.Expiry != nil && d.Expiry.Before(h.hard) {
			h.hard = *d.Expiry
		}
		failures = 0
		delay = interval
		if first {
			delay = interval/2 + rand.N(interval/2+1)
			first = false
		}
		now := time.Now()
		until := now.Add(min(delay+timeout, h.hard.Sub(now)))
		if !until.After(now) || ctx.Err() != nil {
			return errors.New("heartbeat confirmation expired")
		}
		h.publish(Status{ProductID: d.ProductID, NodeID: d.NodeID, LicenseID: d.LicenseID,
			FeatureMask: *d.Features, EntitlementVersion: d.Version, until: until,
			window: d.Grace.Window(sent, d.SessionExpires, d.Expiry, grace)})
		if !watch {
			return nil
		}
	}
}

// Exactly one request may be in flight. Report suspension even when blocked
// in transport or signing code. Drain that request before releasing the lock.
func (h *stream) next(ctx context.Context, delay time.Duration, send func() (reply, error)) (time.Time, reply, error) {
	type result struct {
		sent time.Time
		r    reply
		err  error
	}
	if !h.hard.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, h.hard)
		defer cancel()
	}
	done := make(chan result, 1)
	go func() {
		if delay > 0 {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
		}
		if ctx.Err() != nil {
			done <- result{err: ctx.Err()}
			return
		}
		sent := time.Now()
		r, err := send()
		done <- result{sent, r, err}
	}()
	var suspend <-chan time.Time
	if !h.last.until.IsZero() {
		timer := time.NewTimer(time.Until(h.last.until))
		defer timer.Stop()
		suspend = timer.C
	}
	for {
		select {
		case <-ctx.Done():
			h.publish(Status{})
			<-done
			return time.Time{}, reply{}, ctx.Err()
		case <-suspend:
			h.publish(Status{})
			suspend = nil
		case res := <-done:
			if ctx.Err() != nil {
				return time.Time{}, reply{}, ctx.Err()
			}
			return res.sent, res.r, res.err
		}
	}
}
