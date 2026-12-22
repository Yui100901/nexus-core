// Package seatlock coordinates seat admissions and administrative changes.
// Acquire the lifecycle barrier, license slot and optional device slot in
// that order, before opening a transaction. Hold through seat publication.
package seatlock

import (
	"context"
	"hash/maphash"
	"sync"
)

const stripes = 256

// Coordinator is local to one application. Use New and never copy it.
// Fixed stripes bound memory regardless of the number of licenses or devices.
type Coordinator struct {
	barrier  sync.RWMutex
	licenses [stripes]chan struct{}
	devices  [stripes]chan struct{}
	seed     maphash.Seed
}

func New() *Coordinator {
	c := &Coordinator{seed: maphash.MakeSeed()}
	for i := range c.licenses {
		c.licenses[i] = make(chan struct{}, 1)
		c.devices[i] = make(chan struct{}, 1)
	}
	return c
}

// LockExclusive serializes changes that can span multiple licenses.
func (c *Coordinator) LockExclusive() func() {
	c.barrier.Lock()
	return c.barrier.Unlock
}

// LockLicense serializes a single license with its heartbeats and enrollments.
func (c *Coordinator) LockLicense(ctx context.Context, id uint) (func(), error) {
	_, unlock, err := c.LockResolved(ctx, func() (uint, error) { return id, nil })
	return unlock, err
}

// LockResolved takes the shared barrier before looking up the license ID.
// The resolver must release any database connection before returning. The ID
// selects a slot only. Callers must recheck the grant under that slot.
func (c *Coordinator) LockResolved(ctx context.Context, resolve func() (uint, error)) (id uint, unlock func(), err error) {
	c.barrier.RLock()
	// Transfer ownership only on success. A resolver error or panic must
	// release the barrier here, before the caller can install a defer.
	defer func() {
		if unlock == nil {
			c.barrier.RUnlock()
		}
	}()
	id, err = resolve()
	if err != nil {
		return 0, nil, err
	}
	slot := c.licenses[id%stripes]
	if err := acquire(ctx, slot); err != nil {
		return 0, nil, err
	}
	return id, func() {
		<-slot
		c.barrier.RUnlock()
	}, nil
}

// LockEnrollment also serializes the same device across different licenses.
func (c *Coordinator) LockEnrollment(ctx context.Context, id uint, deviceCode string) (func(), error) {
	slot := c.devices[maphash.String(c.seed, deviceCode)%stripes]
	release, err := c.LockLicense(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := acquire(ctx, slot); err != nil {
		release()
		return nil, err
	}
	return func() {
		<-slot
		release()
	}, nil
}

func acquire(ctx context.Context, slot chan struct{}) error {
	select {
	case slot <- struct{}{}:
		// A cancellation can race an available slot.
		if err := ctx.Err(); err != nil {
			<-slot
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
