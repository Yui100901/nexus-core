package api

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"nexus-core/api/dto"
	"nexus-core/domain/service"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// AccessController 处理客户端心跳请求
// 负责验证许可证、管理节点绑定和控制并发访问
type AccessController struct {
	gate         *accessGate
	offlineGrace time.Duration
	wsMu         sync.Mutex
	wsHandlers   sync.WaitGroup
	wsContext    context.Context
	closeSockets context.CancelFunc
	as           *service.AccessService
}

func newAccessController(rt *service.Runtime, db *gorm.DB, settings accessSettings) *AccessController {
	wsContext, closeSockets := context.WithCancel(context.Background())
	return &AccessController{
		wsContext:    wsContext,
		closeSockets: closeSockets,
		gate:         settings.gate(db),
		offlineGrace: settings.grace,
		as:           rt.Access(),
	}
}

// CloseWebSockets releases connections hijacked by /access/ws during shutdown.
func (c *AccessController) CloseWebSockets() {
	c.wsMu.Lock()
	c.closeSockets()
	c.wsMu.Unlock()
	c.wsHandlers.Wait()
}

// RegisterRoutes 注册访问相关的路由
func (c *AccessController) RegisterRoutes(r *gin.Engine) {
	g := r.Group("/access")
	{
		g.GET("/ws", c.AccessWebSocket)
		g.POST("/secure", c.secureHTTP)
		g.POST("/register", c.Register)
		g.POST("/heartbeat", c.Heartbeat)
	}
	r.DELETE("/node-bindings/session", c.RevokeSession)
	r.GET("/products/:id/access-security", c.getPolicy)
	r.POST("/products/:id/access-security", c.changePolicy)
	r.POST("/licenses/:id/device-grants", c.deviceGrant)
}

// Register 自动注册
// 客户端启动时，会自动注册，进行绑定
// @Summary Client auto bind
// @Description 注册成功后返回 feature_mask、entitlement_version 和 expired_at。
// @Tags access
// @Accept json
// @Produce json
// @Param Authorization header string false "Bearer previous access session or node credential for rotation only"
// @Param body body dto.RegisterCommand true "Register"
// @Success 200 {object} api.CommonResponse
// @Failure 400 {object} api.CommonResponse
// @Failure 403 {object} api.CommonResponse
// @Failure 404 {object} api.CommonResponse
// @Failure 409 {object} api.CommonResponse
// @Failure 500 {object} api.CommonResponse
// @Failure 503 {object} api.CommonResponse
// @Security
// @Router /access/register [post]
func (c *AccessController) Register(ctx *gin.Context) {
	var cmd dto.RegisterCommand
	if err := ctx.ShouldBindJSON(&cmd); err != nil {
		accessFailure(ctx, service.ErrBadRequest(err.Error()))
		return
	}

	writeAccessResponse(ctx, c.register(ctx.Request.Context(), cmd, bearerToken(ctx)))
}

func writeAccessResponse(ctx *gin.Context, result CommonResponse) {
	if result.Code == http.StatusServiceUnavailable {
		ctx.Header("Retry-After", "1")
	}
	ctx.JSON(result.Code, result)
}

func (c *AccessController) register(ctx context.Context, cmd dto.RegisterCommand, token string) CommonResponse {
	var sessionToken string
	if strings.HasPrefix(token, service.SessionTokenPrefix) {
		sessionToken, token = token, ""
	}
	return c.gate.run(ctx, func() (any, error) {
		return c.as.Register(ctx, service.AccessCommand{
			NodeToken:       token,
			PreviousSession: sessionToken,
			RequestSession:  cmd.RequestSession,
			DeviceCode:      cmd.DeviceCode,
			LicenseKey:      cmd.LicenseKey,
			ProductID:       cmd.ProductID,
			VersionCode:     cmd.VersionCode,
		})
	})
}

// Heartbeat 处理客户端业务心跳
// 客户端定期发送心跳以验证许可证有效性并更新节点状态
// 若期间在线的节点解绑，或过期等操作会导致强制下线
// @Summary Client heartbeat
// @Description 成功心跳返回同一授权的 feature_mask、entitlement_version 和 expired_at。空字符串清空权益，同一绑定只应用较新版本。
// @Tags access
// @Accept json
// @Produce json
// @Param Authorization header string false "Bearer access session when license_key is omitted"
// @Param body body dto.HeartbeatCommand true "Heartbeat"
// @Success 200 {object} api.CommonResponse
// @Failure 400 {object} api.CommonResponse
// @Failure 403 {object} api.CommonResponse
// @Failure 404 {object} api.CommonResponse
// @Failure 409 {object} api.CommonResponse
// @Failure 500 {object} api.CommonResponse
// @Failure 503 {object} api.CommonResponse
// @Security
// @Router /access/heartbeat [post]
func (c *AccessController) Heartbeat(ctx *gin.Context) {
	var cmd dto.HeartbeatCommand
	if err := ctx.ShouldBindJSON(&cmd); err != nil {
		accessFailure(ctx, service.ErrBadRequest(err.Error()))
		return
	}

	token := bearerToken(ctx)
	// Legacy HTTP clients may send unrelated authorization headers with the key.
	if cmd.LicenseKey != "" && !strings.HasPrefix(token, service.SessionTokenPrefix) {
		token = ""
	}
	writeAccessResponse(ctx, c.heartbeat(ctx.Request.Context(), cmd, token))
}

func (c *AccessController) heartbeat(ctx context.Context, cmd dto.HeartbeatCommand, token string) CommonResponse {
	if cmd.LicenseKey == "" && token == "" {
		return accessError(service.ErrBadRequest("license_key or access session required"))
	}
	if cmd.LicenseKey != "" && token != "" {
		return accessError(service.ErrBadRequest("provide either license_key or access session"))
	}
	return c.gate.run(ctx, func() (any, error) {
		if cmd.LicenseKey == "" {
			return c.as.HeartbeatSession(ctx, cmd.DeviceCode, cmd.ProductID, cmd.VersionCode, token)
		}
		return c.as.Heartbeat(ctx, cmd.DeviceCode, cmd.ProductID, cmd.VersionCode, cmd.LicenseKey)
	})
}

// RevokeSession 仅撤销指定绑定的短期接入会话。
// @Summary Revoke one device access session
// @Tags access
// @Accept json
// @Produce json
// @Param body body dto.UnbindCommand true "Target binding"
// @Success 200 {object} api.CommonResponse
// @Failure 400 {object} api.CommonResponse
// @Failure 401 {object} api.CommonResponse
// @Failure 404 {object} api.CommonResponse
// @Failure 500 {object} api.CommonResponse
// @Router /node-bindings/session [delete]
func (c *AccessController) RevokeSession(ctx *gin.Context) {
	var cmd dto.UnbindCommand
	if err := ctx.ShouldBindJSON(&cmd); err != nil {
		BadRequest(ctx, err.Error())
		return
	}
	if err := c.as.RevokeSession(ctx.Request.Context(), cmd.NodeID, cmd.LicenseID); err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, nil)
}
