// Package secureclient keeps one signed device subscription online. The
// business application supplies trusted configuration, not protocol messages.
package secureclient

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"time"

	"nexus-core/secureaccess"
)

// Options identifies a binding. Keep StateDir private and stable. LicenseKey
// and the optional recovery DeviceGrant are used only for explicit enrollment.
type Options struct {
	Profile                 secureaccess.Profile
	StateDir, URL, Version  string
	LicenseKey, DeviceGrant string
	Device                  string // optional; defaults to a code derived from this app and the device public key
	MQTTChannel, MQTTPrefix string
	Grace                   time.Duration // zero by default, never longer than the service allows
}

// Status is a live decision. Replace earlier values on every callback, including
// the zero value on suspension. Do not store it on disk or latch a success.
type Status struct {
	ProductID, NodeID, LicenseID uint
	EntitlementVersion           uint64
	FeatureMask                  string
	Offline                      bool
	until                        time.Time
	window                       secureaccess.GraceWindow
}

// Active checks the deadline even if the process was asleep between updates.
func (s Status) Active() bool {
	now := time.Now()
	return now.Before(s.until) && now.UTC().Before(s.until.UTC()) &&
		(!s.Offline || s.window.Remaining(now) > 0)
}

// Run enrolls only if session state is absent, then serially maintains v2
// heartbeats until cancellation or a terminal error. Update must be quick,
// e.g. store the latest Status in an atomic.Value. Run suspends on exit.
func Run(ctx context.Context, opts Options, update func(Status)) error {
	return run(ctx, opts, "", true, update)
}

// Once performs an explicit diagnostic operation followed by one heartbeat.
// It provides no continuing entitlement. Use Run for normal application use.
func Once(ctx context.Context, opts Options, op string, compact bool, update func(Status)) error {
	switch op {
	case "register", "activate", "heartbeat", "resume":
		return run(ctx, opts, op, compact, update)
	}
	return errors.New("invalid one-shot operation")
}

func run(ctx context.Context, opts Options, op string, compact bool, update func(Status)) error {
	watch := op == ""
	if update == nil {
		return errors.New("missing status callback")
	}
	if watch {
		update(Status{})
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if opts.Profile.ProductID == 0 || opts.Profile.AppKey == "" || opts.StateDir == "" || opts.Version == "" ||
		opts.Grace < 0 || opts.Grace > secureaccess.MaxGrace || (!watch && opts.Grace != 0) {
		return errors.New("invalid application profile, state directory, version or grace")
	}
	dir := opts.StateDir
	create := watch || op == "register" || op == "activate"
	if create && opts.LicenseKey != "" {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	if err := privatePath(dir, true); err != nil {
		return err
	}
	unlock, err := lock(dir)
	if err != nil {
		return errors.New("device state is in use or cannot be locked")
	}
	defer unlock()
	s, err := load(dir, create)
	if err != nil {
		return err
	}
	if watch {
		switch {
		case s.Certificate == "":
			op = "register"
		case s.SessionExpires.IsZero() || time.Until(s.SessionExpires) <= timeout:
			// An idle signed session can rotate using the bound certificate.
			// Never resume in response to a rejection.
			op = "resume"
		default:
			op = "heartbeat"
		}
	}
	c := client{compact: compact, profile: opts.Profile}
	if op == "register" || op == "activate" {
		if opts.LicenseKey == "" {
			return errors.New("first enrollment requires a License Key")
		}
		c.licenseKey, c.grant = opts.LicenseKey, opts.DeviceGrant
	}
	c.proof, err = attestation()
	if err != nil {
		return err
	}
	c.signer, err = deviceSigner(dir, s.Certificate == "")
	if err != nil {
		return err
	}
	device := opts.Device
	if device == "" {
		device = s.Device
		if device == "" {
			pub, ok := c.signer.Public().(*ecdsa.PublicKey)
			if !ok {
				return errors.New("expected P-256 device key")
			}
			digest := sha256.Sum256([]byte(opts.Profile.AppKey + ":" + secureaccess.PublicKey(pub)))
			device = fmt.Sprintf("device-%x", digest[:16])
		}
	}
	c.id = identity{DeviceCode: device, VersionCode: opts.Version, ProductID: opts.Profile.ProductID}
	if opts.MQTTPrefix == "" {
		opts.MQTTPrefix = "nexus/access/v1"
	}
	wire := connection{ctx: ctx, endpoint: opts.URL, prefix: opts.MQTTPrefix, channel: opts.MQTTChannel}
	defer wire.close()
	if watch {
		defer update(Status{})
	}
	c.exchange = wire.send
	cert, err := c.prepare(dir, op, &s)
	if err != nil {
		return err
	}
	c.licenseKey, c.grant = "", ""
	return c.heartbeats(ctx, dir, s, cert, watch, opts.Grace, update)
}
