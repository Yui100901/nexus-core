package api

import (
	"strings"

	"nexus-core/api/dto"
	"nexus-core/domain/service"

	"github.com/gin-gonic/gin"
)

// AccessController 处理客户端心跳请求
// 负责验证许可证、管理节点绑定和控制并发访问
type AccessController struct {
	gate *accessGate
	ls   *service.LicenseService // 许可证服务，处理许可证验证和激活
	ns   *service.NodeService    // 节点服务，管理节点创建和绑定
	ps   *service.ProductService // 产品服务，处理产品版本验证
	as   *service.AccessService  // 新增：业务服务层
}

// NewAccessController 创建新的访问控制器实例
func NewAccessController() *AccessController {
	ls := service.NewLicenseService()
	ns := service.NewNodeService()
	ps := service.NewProductService()
	as := service.NewAccessService(ls, ns, ps)
	return &AccessController{
		gate: newAccessGate(),
		ls:   ls,
		ns:   ns,
		ps:   ps,
		as:   as,
	}
}

// RegisterRoutes 注册访问相关的路由
func (c *AccessController) RegisterRoutes(r *gin.Engine) {
	g := r.Group("/access")
	{
		g.POST("/register", c.Register)
		g.POST("/heartbeat", c.Heartbeat)
	}
	r.DELETE("/node-bindings/session", c.RevokeSession)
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

	token := bearerToken(ctx)
	var sessionToken string
	if strings.HasPrefix(token, service.SessionTokenPrefix) {
		sessionToken, token = token, ""
	}
	c.gate.serve(ctx, func() (any, error) {
		return c.as.Register(ctx.Request.Context(), service.AccessCommand{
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

// Heartbeat 现在也很薄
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
	if cmd.LicenseKey == "" && token == "" {
		accessFailure(ctx, service.ErrBadRequest("license_key or access session required"))
		return
	}
	// Legacy clients may send unrelated authorization headers with the key.
	if cmd.LicenseKey != "" && strings.HasPrefix(token, service.SessionTokenPrefix) {
		accessFailure(ctx, service.ErrBadRequest("provide either license_key or access session"))
		return
	}
	c.gate.serve(ctx, func() (any, error) {
		if cmd.LicenseKey == "" {
			return c.as.HeartbeatSession(ctx.Request.Context(), cmd.DeviceCode, cmd.ProductID, cmd.VersionCode, token)
		}
		return c.as.Heartbeat(ctx.Request.Context(), cmd.DeviceCode, cmd.ProductID, cmd.VersionCode, cmd.LicenseKey)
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
