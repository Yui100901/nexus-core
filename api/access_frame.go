package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin/binding"

	"nexus-core/api/dto"
	"nexus-core/domain/service"
)

const maxAccessFrame = 16 << 10

var accessID = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")

// Credentials belong to an individual operation, never to the connection.
type accessFrame struct {
	AppKey    string `json:"app_key,omitempty"`
	Sealed    string `json:"sealed,omitempty"`
	raw       []byte
	RequestID string          `json:"request_id"`
	Op        string          `json:"op"`
	Token     string          `json:"token,omitempty"`
	Data      json.RawMessage `json:"data"`
}

type accessReply struct {
	sealed    json.RawMessage
	RequestID string `json:"request_id,omitempty"`
	Op        string `json:"op,omitempty"`
	CommonResponse
	RetryAfter int `json:"retry_after,omitempty"`
}

func (r accessReply) MarshalJSON() ([]byte, error) {
	if r.sealed != nil {
		return r.sealed, nil
	}
	type plain accessReply
	return json.Marshal(plain(r))
}

func (f accessFrame) reply(res CommonResponse) accessReply {
	r := accessReply{RequestID: f.RequestID, Op: f.Op, CommonResponse: res}
	if res.Reason == "service_overloaded" {
		r.RetryAfter = 1
	}
	return r
}

func (f accessFrame) failure(err error) accessReply {
	return f.reply(accessError(err))
}

func decodeAccessJSON(raw []byte, value any) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(value) == nil && dec.Decode(new(any)) == io.EOF
}

func parseAccessFrame(raw []byte) (accessFrame, *accessReply) {
	var f accessFrame
	if len(raw) > maxAccessFrame || !utf8.Valid(raw) || !decodeAccessJSON(raw, &f) || !accessID.MatchString(f.RequestID) {
		// Never echo an untrusted field name, token or invalid request ID.
		r := accessFrame{}.failure(service.ErrBadRequest("invalid access frame"))
		return accessFrame{}, &r
	}
	switch f.Op {
	case "secure":
		if f.Sealed == "" || f.AppKey == "" || f.Token != "" || f.Data != nil {
			r := f.failure(service.ErrBadRequest("invalid secure envelope"))
			return accessFrame{}, &r
		}
		f.raw = raw
		return f, nil
	case "register", "activate", "heartbeat":
		if f.AppKey != "" || f.Sealed != "" {
			r := f.failure(service.ErrBadRequest("unexpected secure fields"))
			return accessFrame{}, &r
		}
		return f, nil
	default:
		r := accessFrame{RequestID: f.RequestID}.failure(service.ErrBadRequest("invalid access operation"))
		return accessFrame{}, &r
	}
}

func (c *AccessController) executeFrame(ctx context.Context, f accessFrame) accessReply {
	ctx = service.WithAuditOperator(ctx, "client")
	switch f.Op {
	case "secure":
		return c.executeSecure(ctx, f)
	case "register", "activate":
		var cmd dto.RegisterCommand
		if !decodeAccessJSON(f.Data, &cmd) || binding.Validator.ValidateStruct(&cmd) != nil {
			return f.failure(service.ErrBadRequest("invalid registration data"))
		}
		if f.Token != "" && !(strings.HasPrefix(f.Token, service.SessionTokenPrefix) && cmd.RequestSession) && !strings.HasPrefix(f.Token, service.NodeTokenPrefix) {
			return f.failure(service.ErrBadRequest("invalid rotation credential"))
		}
		return f.reply(c.register(ctx, cmd, f.Token))
	case "heartbeat":
		var cmd dto.HeartbeatCommand
		if !decodeAccessJSON(f.Data, &cmd) || binding.Validator.ValidateStruct(&cmd) != nil {
			return f.failure(service.ErrBadRequest("invalid heartbeat data"))
		}
		return f.reply(c.heartbeat(ctx, cmd, f.Token))
	default:
		return f.failure(service.ErrBadRequest("invalid access operation"))
	}
}
