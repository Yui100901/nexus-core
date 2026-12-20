// Package accessclient runs one registration and one session heartbeat.
// Its caller provides a synchronous exchange over a single connection.
package accessclient

import (
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

type Config struct {
	op, key, previous string
	identity          device
}

type device struct {
	Code           string `json:"device_code"`
	ProductID      uint   `json:"product_id"`
	Version        string `json:"version_code"`
	LicenseKey     string `json:"license_key,omitempty"`
	RequestSession bool   `json:"request_session,omitempty"`
}

func Parse() (Config, error) {
	var c Config
	flag.StringVar(&c.op, "op", "register", "register or activate")
	flag.StringVar(&c.identity.Code, "device", "", "device code")
	flag.UintVar(&c.identity.ProductID, "product-id", 0, "product ID")
	flag.StringVar(&c.identity.Version, "version", "1.0.0", "version code")
	flag.Parse()
	c.key = os.Getenv("NEXUS_LICENSE_KEY")
	c.previous = os.Getenv("NEXUS_SESSION_TOKEN")
	if flag.NArg() != 0 || (c.op != "register" && c.op != "activate") ||
		c.identity.Code == "" || c.identity.ProductID == 0 || c.identity.Version == "" || c.key == "" {
		return Config{}, errors.New("provide -device, -product-id, -version, -op register|activate and NEXUS_LICENSE_KEY")
	}
	if c.previous != "" && !strings.HasPrefix(c.previous, "session_") {
		return Config{}, errors.New("expected an access session in NEXUS_SESSION_TOKEN")
	}
	return c, nil
}

type Request struct {
	ID    string `json:"request_id"`
	Op    string `json:"op"`
	Token string `json:"token,omitempty"`
	Data  device `json:"data"`
}

type Reply struct {
	ID        string   `json:"request_id"`
	Op        string   `json:"op"`
	Code      int      `json:"code"`
	Reason    string   `json:"reason"`
	Retryable bool     `json:"retryable"`
	Data      snapshot `json:"data"`
}

type snapshot struct {
	NodeID           uint       `json:"node_id"`
	LicenseID        uint       `json:"license_id"`
	ProductID        uint       `json:"product_id"`
	SessionToken     string     `json:"session_token"`
	SessionExpiresAt time.Time  `json:"session_expires_at"`
	ExpiredAt        *time.Time `json:"expired_at"`
	Version          uint64     `json:"entitlement_version"`
	FeatureMask      *string    `json:"feature_mask"`
	Online           bool       `json:"online"`
}

func (c Config) Run(exchange func(Request) (Reply, error)) error {
	send := func(op, token string, data device) (snapshot, error) {
		req := Request{ID: rand.Text(), Op: op, Token: token, Data: data}
		reply, err := exchange(req)
		if err != nil {
			return snapshot{}, err
		}
		if reply.ID != req.ID || reply.Op != req.Op {
			return snapshot{}, errors.New("response does not match the request")
		}
		if reply.Code != 200 {
			return snapshot{}, fmt.Errorf("%s failed code=%d reason=%q retryable=%t", op, reply.Code, reply.Reason, reply.Retryable)
		}
		d, now := reply.Data, time.Now()
		if d.NodeID == 0 || d.LicenseID == 0 || d.ProductID != data.ProductID || d.Version == 0 || d.FeatureMask == nil ||
			!d.SessionExpiresAt.After(now) || (d.ExpiredAt != nil && !d.ExpiredAt.After(now)) {
			return snapshot{}, errors.New("invalid or expired access snapshot")
		}
		return d, nil
	}

	enrollment := c.identity
	enrollment.LicenseKey, enrollment.RequestSession = c.key, true
	bound, err := send(c.op, c.previous, enrollment)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(bound.SessionToken, "session_") {
		return errors.New("no access session issued")
	}
	// Send only the new session and device identity. Never retry with the key.
	beat, err := send("heartbeat", bound.SessionToken, c.identity)
	if err != nil {
		return err
	}
	if !beat.Online || beat.NodeID != bound.NodeID || beat.LicenseID != bound.LicenseID || beat.Version < bound.Version {
		return errors.New("heartbeat did not confirm this binding")
	}
	fmt.Printf("%s ok node_id=%d license_id=%d heartbeat online=true\n", c.op, beat.NodeID, beat.LicenseID)
	return nil
}
