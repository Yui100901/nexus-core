package seatlock

import (
	"context"
	"errors"
	"testing"
	"time"
)

func assertBarrierHeld(t *testing.T, c *Coordinator) {
	t.Helper()
	if c.barrier.TryLock() {
		c.barrier.Unlock()
		t.Fatal("cross-license cleanup could run during admission")
	}
}

func assertBarrierAvailable(t *testing.T, c *Coordinator) {
	t.Helper()
	if !c.barrier.TryLock() {
		t.Fatal("lifecycle barrier leaked")
	}
	c.barrier.Unlock()
}

func TestLockResolvedProtectsLookupAndAdmission(t *testing.T) {
	c := New()
	id, release, err := c.LockResolved(t.Context(), func() (uint, error) {
		assertBarrierHeld(t, c)
		return 42, nil
	})
	if err != nil || id != 42 {
		t.Fatalf("unexpected resolution: %d, %v", id, err)
	}
	assertBarrierHeld(t, c)
	release()
	assertBarrierAvailable(t, c)
}

func TestFailedLookupReleasesBarrier(t *testing.T) {
	c := New()
	failed := errors.New("lookup failed")
	_, unlock, err := c.LockResolved(t.Context(), func() (uint, error) { return 0, failed })
	if err != failed || unlock != nil {
		t.Fatalf("unexpected lock result: %v", err)
	}
	assertBarrierAvailable(t, c)
	func() {
		defer func() {
			if recover() != failed {
				t.Fatal("lookup panic was swallowed")
			}
		}()
		_, _, _ = c.LockResolved(t.Context(), func() (uint, error) { panic(failed) })
	}()
	assertBarrierAvailable(t, c)
}

func TestBusyLicenseCancellation(t *testing.T) {
	c := New()
	release, err := c.LockLicense(t.Context(), 42)
	if err != nil {
		t.Fatal(err)
	}
	assertBarrierHeld(t, c)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	resolved, done := make(chan struct{}), make(chan error, 1)
	go func() {
		_, unlock, err := c.LockResolved(ctx, func() (uint, error) { close(resolved); return 42, nil })
		if unlock != nil {
			unlock()
		}
		done <- err
	}()
	<-resolved
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation, got %v", err)
		}
	case <-time.After(5 * time.Second):
		release()
		t.Fatal("license waiter ignored cancellation")
	}
	assertBarrierHeld(t, c)
	release()
	assertBarrierAvailable(t, c)
}

func TestBusyDeviceDeadlineReleasesLicense(t *testing.T) {
	c := New()
	release, err := c.LockEnrollment(t.Context(), 1, "same-device")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if unlock, err := c.LockEnrollment(ctx, 2, "same-device"); unlock != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected device slot timeout, got %v", err)
	}
	// The failed enrollment should have released license 2 independently
	// of the device still held by license 1.
	retry, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	other, err := c.LockLicense(retry, 2)
	if err != nil {
		t.Fatal(err)
	}
	other()
	release()
	assertBarrierAvailable(t, c)
}
