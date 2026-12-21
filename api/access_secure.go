package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gin-gonic/gin/binding"

	"nexus-core/api/dto"
	"nexus-core/domain/service"
	"nexus-core/secureaccess"
)

type policyInput struct {
	Action  string `json:"action" binding:"required,oneof=enable rotate"`
	Confirm bool   `json:"confirm" binding:"required"`
}

type grantInput struct {
	DeviceCode string `json:"device_code" binding:"required"`
	Confirm    bool   `json:"confirm" binding:"required"`
}

// @Summary Read the public application profile
// @Tags products
// @Param id path uint true "Product ID"
// @Success 200 {object} api.CommonResponse
// @Router /products/{id}/access-security [get]
func (c *AccessController) getPolicy(ctx *gin.Context) {
	id, err := UintParamOrQuery(ctx, "id")
	if err != nil || id == 0 {
		BadRequest(ctx, "invalid product")
		return
	}
	p, err := service.ProductAccessPolicy(ctx.Request.Context(), id)
	if err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, p)
}

// @Summary Enable secure application access or rotate its keys and revoke current sessions
// @Tags products
// @Accept json
// @Param id path uint true "Product ID"
// @Param body body api.policyInput true "Action and explicit confirmation"
// @Success 200 {object} api.CommonResponse
// @Router /products/{id}/access-security [post]
func (c *AccessController) changePolicy(ctx *gin.Context) {
	id, err := UintParamOrQuery(ctx, "id")
	var cmd policyInput
	if err != nil || id == 0 || ctx.ShouldBindJSON(&cmd) != nil {
		BadRequest(ctx, "product, action and confirmation required")
		return
	}
	p, err := service.ConfigureAccess(ctx.Request.Context(), id, cmd.Action)
	if err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, p)
}

// @Summary Revoke one bound device and issue a single-use recovery grant
// @Tags licenses
// @Accept json
// @Param id path uint true "License ID"
// @Param body body api.grantInput true "Device and explicit confirmation"
// @Success 200 {object} api.CommonResponse
// @Router /licenses/{id}/device-grants [post]
func (c *AccessController) deviceGrant(ctx *gin.Context) {
	id, err := UintParamOrQuery(ctx, "id")
	var cmd grantInput
	if err != nil || id == 0 || ctx.ShouldBindJSON(&cmd) != nil {
		BadRequest(ctx, "device and confirmation required")
		return
	}
	g, err := service.NewDeviceGrant(ctx.Request.Context(), id, cmd.DeviceCode)
	if err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, g)
}

// @Summary Signed and encrypted register, activate, resume or heartbeat
// @Description No bearer header. See docs/secure-wire.md. A successful envelope still requires authenticated decryption and checking the inner code.
// @Tags access
// @Accept json
// @Produce json
// @Param body body secureaccess.Envelope true "Signed and encrypted device request"
// @Success 200 {object} secureaccess.Envelope
// @Failure 400 {object} api.CommonResponse
// @Failure 403 {object} api.CommonResponse
// @Failure 503 {object} api.CommonResponse
// @Security
// @Router /access/secure [post]
func (c *AccessController) secureHTTP(ctx *gin.Context) {
	raw, err := io.ReadAll(http.MaxBytesReader(ctx.Writer, ctx.Request.Body, maxAccessFrame))
	f, failure := parseAccessFrame(raw)
	if err != nil || failure != nil || f.Op != "secure" || ctx.Request.URL.RawQuery != "" || len(ctx.Request.Header.Values("Authorization")) != 0 {
		accessFailure(ctx, service.ErrBadRequest("expected a secure envelope only"))
		return
	}
	reply := c.executeSecure(ctx.Request.Context(), f)
	if reply.sealed == nil {
		writeAccessResponse(ctx, reply.CommonResponse)
		return
	}
	ctx.Data(http.StatusOK, "application/json; charset=utf-8", reply.sealed)
}

// The only permissible cleartext responses are failures before a trusted reply
// key is available, overload and unrecoverable errors. Never expose raw results.
func (c *AccessController) executeSecure(ctx context.Context, f accessFrame) (reply accessReply) {
	timing := c.gate.timing
	var sample accessSample
	if timing != nil {
		sample.start = time.Now()
		// Release the gate before aggregating or writing a summary.
		defer func() { timing.add(sample, time.Now()) }()
	}
	if !c.gate.acquire(ctx) {
		c.gate.stats.rejected.Add(1)
		return f.reply(accessOverloaded())
	}
	code := 0
	defer func() {
		<-c.gate.active
		if reply.sealed == nil {
			code = reply.Code
		}
		c.gate.stats.record(code)
	}()
	if timing != nil {
		sample.enter = time.Now()
	}
	ctx, opened, err := service.OpenSecure(service.WithAuditOperator(ctx, "client"), f.AppKey, f.raw)
	if err != nil {
		return f.failure(err)
	}
	if timing != nil {
		sample.open = time.Now()
	}
	req := opened.Request
	result, err := c.runSecure(ctx, req)
	if timing != nil {
		sample.business = time.Now()
	}
	res := CommonResponse{Code: 200, Message: "ok", Data: result}
	if err != nil {
		res = accessError(err)
	}
	body, err := json.Marshal((accessFrame{Op: req.Op, RequestID: req.RequestID}).reply(res))
	if err != nil {
		return f.failure(service.ErrInternal("encode secure reply"))
	}
	b, err := opened.SealResponse(body)
	if err != nil {
		return f.failure(service.ErrInternal("protect secure reply"))
	}
	code = res.Code
	return accessReply{sealed: b}
}

func (c *AccessController) runSecure(ctx context.Context, r secureaccess.Request) (any, error) {
	if r.Token != "" && !strings.HasPrefix(r.Token, service.SessionTokenPrefix) {
		return nil, service.ErrBadRequest("expected a device session")
	}
	switch r.Op {
	case "activate", "register":
		var cmd dto.RegisterCommand
		if !decodeAccessJSON(r.Data, &cmd) || binding.Validator.ValidateStruct(&cmd) != nil || !cmd.RequestSession {
			return nil, service.ErrBadRequest("secure registration requires a key and request_session")
		}
		if err := service.AcceptProof(ctx, cmd.ProductID, cmd.DeviceCode); err != nil {
			return nil, err
		}
		return c.as.Register(ctx, service.AccessCommand{ProductID: cmd.ProductID, DeviceCode: cmd.DeviceCode, VersionCode: cmd.VersionCode, LicenseKey: cmd.LicenseKey, RequestSession: true, PreviousSession: r.Token})
	case "heartbeat", "resume":
		var cmd dto.AccessBaseCommand
		if !decodeAccessJSON(r.Data, &cmd) || binding.Validator.ValidateStruct(&cmd) != nil {
			return nil, service.ErrBadRequest("invalid device identity")
		}
		if r.Op == "heartbeat" {
			return c.as.SecureHeartbeatWithGrace(ctx, cmd.DeviceCode, cmd.ProductID, cmd.VersionCode, c.offlineGrace)
		}
		if err := service.AcceptProof(ctx, cmd.ProductID, cmd.DeviceCode); err != nil {
			return nil, err
		}
		return c.as.Resume(ctx, cmd.DeviceCode, cmd.ProductID, cmd.VersionCode)
	default:
		return nil, service.ErrBadRequest("invalid secure operation")
	}
}

// Validate the optional allowance at route setup, before opening a listener.
func configuredOfflineGrace() time.Duration {
	value, ok := os.LookupEnv("NEXUS_OFFLINE_GRACE_SECONDS")
	if !ok {
		return 0
	}
	seconds, err := strconv.ParseUint(value, 10, 16)
	if err != nil || time.Duration(seconds)*time.Second > secureaccess.MaxGrace {
		panic("NEXUS_OFFLINE_GRACE_SECONDS must be an integer between 0 and 120")
	}
	return time.Duration(seconds) * time.Second
}
