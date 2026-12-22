// Package totp provides the existing six-digit authenticator code format.
// Rate limiting and replay protection are managed by the application.
package totp

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/binary"
	"fmt"
	"time"
)

// RFC 6238 / 4226, SHA-1 for authenticator compatibility, 30 s, six digits.
func Code(seed []byte, step int64) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step))
	h := hmac.New(sha1.New, seed)
	h.Write(counter[:])
	digest := h.Sum(nil)
	offset := digest[len(digest)-1] & 15
	code := binary.BigEndian.Uint32(digest[offset:]) & 0x7fffffff
	return fmt.Sprintf("%06d", code%1000000)
}

// Match returns the latest matching step or zero. Accept the preceding step
// for network delay, never a future one. The caller must claim it atomically.
func Match(seed []byte, code string, now time.Time) int64 {
	step := now.Unix() / 30
	var match int64
	for _, candidate := range []int64{step - 1, step} {
		if subtle.ConstantTimeCompare([]byte(code), []byte(Code(seed, candidate))) == 1 {
			match = candidate
		}
	}
	return match
}
