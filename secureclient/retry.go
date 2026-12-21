package secureclient

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"time"
)

const maxRetries = 5
const maxWait = 16 * time.Second

type retry struct {
	cause   string
	network bool
	minimum time.Duration
}

func (e *retry) Error() string { return e.cause }

func (e *retry) delay(attempt int) time.Duration {
	limit := time.Second << min(attempt, maxRetries-1)
	lo := max(limit/2, e.minimum)
	return lo + rand.N(min(lo*2, maxWait)-lo+1)
}

// Only a known transport outage can qualify for offline use. Do not treat
// a bad certificate, broker rejection, or malformed frame as an outage.
func transportError(err error) error {
	var verification *tls.CertificateVerificationError
	var op *net.OpError
	var ne net.Error
	if !errors.As(err, &verification) &&
		(errors.Is(err, io.EOF) || (errors.As(err, &ne) && ne.Timeout()) ||
			(errors.As(err, &op) && (op.Op == "read" || op.Op == "write" || op.Op == "dial"))) {
		return &retry{cause: "transport disconnected", network: true}
	}
	return errors.New("transport authentication or exchange failed")
}

func refusal(r reply) error {
	switch {
	case r.Retryable && r.Code == 503 && r.Reason == "service_overloaded" && r.RetryAfter >= 0 && r.RetryAfter <= 16:
		return &retry{cause: "service overloaded", minimum: time.Duration(max(1, r.RetryAfter)) * time.Second}
	case r.Retryable && ((r.Code == 409 && r.Reason == "seat_limit_reached") ||
		(r.Code == 500 && r.Reason == "service_unavailable")):
		return &retry{cause: "access temporarily unavailable"}
	}
	return fmt.Errorf("access refused (code=%d reason=%q)", r.Code, r.Reason)
}

func httpFailure(res *http.Response) error {
	switch res.StatusCode {
	case 408, 429, 500, 502, 503, 504:
		seconds := uint64(1)
		if hint := res.Header.Get("Retry-After"); hint != "" {
			n, err := strconv.ParseUint(hint, 10, 64)
			if err != nil || n > 16 {
				return errors.New("retry delay outside budget")
			}
			seconds = max(seconds, n)
		}
		return &retry{cause: "temporary HTTP failure", minimum: time.Duration(seconds) * time.Second}
	}
	return errors.New("expected HTTP 200 with a signed response")
}
