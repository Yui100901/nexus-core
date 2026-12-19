package api

import (
	"nexus-core/api/dto"
	"nexus-core/domain/service"

	"github.com/gin-gonic/gin"
)

// NodeController 处理节点相关的API请求
// 管理节点的创建、查询、绑定等操作
type NodeController struct {
	ns *service.NodeService // 节点服务，处理节点相关的业务逻辑
}

// NewNodeController 创建新的节点控制器实例
func NewNodeController() *NodeController {
	return &NodeController{ns: service.NewNodeService()}
}

// RegisterRoutes 注册节点相关的路由
// 包括节点创建、查询、绑定等操作的路由
func (c *NodeController) RegisterRoutes(r *gin.Engine) {
	nodes := r.Group("/nodes")
	{
		nodes.POST("", c.CreateNode)
		nodes.GET("", c.ListNodes)
		nodes.GET("/:id", c.GetByID)
		nodes.PATCH("/:id", c.UpdateNode)
		nodes.DELETE("/:id", c.DeleteNode)
		nodes.POST("/:id/ban", c.BanNode)
		nodes.POST("/:id/unban", c.UnbanNode)
		nodes.POST("/:id/force-offline", c.ForceOfflineNode)
		nodes.POST("/:id/restore-online", c.RestoreOnlineNode)
	}
	r.GET("/node-devices/:device_code", c.GetByDeviceCode)
	r.POST("/node-bindings", c.AddBinding)
	r.DELETE("/node-bindings", c.Unbind)
	r.DELETE("/node-cleanups/unbound", c.CleanUnboundNode)

	g := r.Group("/node")
	{
		g.POST("/createNode", c.CreateNode)      // 创建节点
		g.GET("/getByID", c.GetByID)             // 根据ID获取节点
		g.GET("/getByDevice", c.GetByDeviceCode) // 根据设备码获取节点
		g.POST("/addBinding", c.AddBinding)      // 添加节点绑定
		g.POST("/unbind", c.Unbind)              // 解绑
		g.POST("/delete", c.DeleteNode)          // 删除节点
		g.POST("/ban", c.BanNode)                // 封禁节点
		g.POST("/unban", c.UnbanNode)            // 解封节点
		g.POST("/forceOffline", c.ForceOfflineNode)
		g.POST("/restoreOnline", c.RestoreOnlineNode)
		g.POST("/cleanUnboundNode", c.CleanUnboundNode)
	}
}

// ListNodes 查询节点列表
// @Summary List nodes
// @Tags nodes
// @Accept json
// @Produce json
// @Param device_code query string false "Device code fuzzy filter"
// @Param status query int false "Node status"
// @Param page query int false "Page"
// @Param page_size query int false "Page Size"
// @Param limit query int false "Limit"
// @Success 200 {object} api.CommonResponse
// @Failure 400 {object} api.CommonResponse
// @Failure 500 {object} api.CommonResponse
// @Router /nodes [get]
func (c *NodeController) ListNodes(ctx *gin.Context) {
	page, err := PaginationQuery(ctx)
	if err != nil {
		BadRequest(ctx, err.Error())
		return
	}
	status, err := IntQueryPtr(ctx, "status")
	if err != nil {
		BadRequest(ctx, "invalid status")
		return
	}
	data, err := c.ns.ListNodes(ctx.Request.Context(), service.ListNodesCommand{
		DeviceCode: StringQuery(ctx, "device_code"),
		Status:     status,
		Limit:      page.Limit,
		Offset:     page.Offset,
	})
	if err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, data)
}

// CreateNode 创建节点
// @Summary Create a node
// @Tags nodes
// @Accept json
// @Produce json
// @Param body body dto.CreateNodeCommand true "Create Node"
// @Success 200 {object} api.CommonResponse{data=service.NodeData}
// @Failure 400 {object} api.CommonResponse
// @Failure 500 {object} api.CommonResponse
// @Router /nodes [post]
func (c *NodeController) CreateNode(ctx *gin.Context) {
	var cmd dto.CreateNodeCommand
	if err := ctx.ShouldBindJSON(&cmd); err != nil {
		BadRequest(ctx, err.Error())
		return
	}
	n, err := c.ns.CreateNode(ctx.Request.Context(), service.CreateNodeCommand{
		DeviceCode: cmd.DeviceCode,
		Metadata:   cmd.Metadata,
	})
	if err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, n)
}

// GetByID 根据 ID 获取节点信息
// @Summary Get node by ID
// @Tags nodes
// @Accept json
// @Produce json
// @Param id path uint true "Node ID"
// @Success 200 {object} api.CommonResponse{data=service.NodeData}
// @Failure 400 {object} api.CommonResponse
// @Failure 404 {object} api.CommonResponse
// @Router /nodes/{id} [get]
func (c *NodeController) GetByID(ctx *gin.Context) {
	id, err := UintParamOrQuery(ctx, "id")
	if err != nil {
		BadRequest(ctx, err.Error())
		return
	}

	data, err := c.ns.GetNodeDataByID(ctx.Request.Context(), id)
	if err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, data)
}

// GetByDeviceCode 根据设备码查询节点
// @Summary Get node by device code
// @Tags nodes
// @Accept json
// @Produce json
// @Param device_code path string true "Device Code"
// @Success 200 {object} api.CommonResponse{data=service.NodeData}
// @Failure 400 {object} api.CommonResponse
// @Failure 404 {object} api.CommonResponse
// @Router /node-devices/{device_code} [get]
func (c *NodeController) GetByDeviceCode(ctx *gin.Context) {
	// 获取 query 参数
	code := ctx.Param("device_code")
	if code == "" {
		code = ctx.Query("device_code")
	}
	if code == "" {
		code = ctx.Query("deviceCode")
	}
	if code == "" {
		BadRequest(ctx, "device_code is required")
		return
	}
	n, err := c.ns.GetByDeviceCode(ctx.Request.Context(), code)
	if err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, n)
}

// AddBinding 手动添加节点绑定
// @Summary Add node binding
// @Tags nodes
// @Accept json
// @Produce json
// @Param body body dto.AddBindingCommand true "Add Binding"
// @Success 200 {object} api.CommonResponse
// @Failure 400 {object} api.CommonResponse
// @Failure 500 {object} api.CommonResponse
// @Router /node-bindings [post]
func (c *NodeController) AddBinding(ctx *gin.Context) {
	var cmd dto.AddBindingCommand
	if err := ctx.ShouldBindJSON(&cmd); err != nil {
		BadRequest(ctx, err.Error())
		return
	}
	if err := c.ns.AddBinding(ctx.Request.Context(), service.AddBindingCommand{
		NodeID:    cmd.NodeID,
		LicenseID: cmd.LicenseID,
	}); err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, "")
}

// Unbind 解除绑定状态
// @Summary Update binding status
// @Tags nodes
// @Accept json
// @Produce json
// @Param body body dto.UnbindCommand true "Update binding status"
// @Success 200 {object} api.CommonResponse
// @Failure 400 {object} api.CommonResponse
// @Failure 500 {object} api.CommonResponse
// @Router /node-bindings [delete]
func (c *NodeController) Unbind(ctx *gin.Context) {
	var cmd dto.UnbindCommand
	if err := ctx.ShouldBindJSON(&cmd); err != nil {
		BadRequest(ctx, err.Error())
		return
	}
	if err := c.ns.UnbindByID(ctx.Request.Context(), service.UnbindCommand{
		NodeID:    cmd.NodeID,
		LicenseID: cmd.LicenseID,
	}); err != nil {
		HandleError(ctx, err)
		return
	}
	SuccessMsg(ctx, "binding status updated")
}

// DeleteNode 删除节点
// @Summary Delete a node
// @Tags nodes
// @Accept json
// @Produce json
// @Param id path uint true "Node ID"
// @Success 200 {object} api.CommonResponse
// @Failure 400 {object} api.CommonResponse
// @Failure 500 {object} api.CommonResponse
// @Router /nodes/{id} [delete]
func (c *NodeController) DeleteNode(ctx *gin.Context) {
	id, err := UintParamOrQuery(ctx, "id")
	if err != nil {
		var cmd struct {
			ID uint `json:"id" binding:"required"`
		}
		if bindErr := ctx.ShouldBindJSON(&cmd); bindErr != nil {
			BadRequest(ctx, err.Error())
			return
		}
		id = cmd.ID
	}
	if err := c.ns.DeleteNode(ctx.Request.Context(), id); err != nil {
		HandleError(ctx, err)
		return
	}
	SuccessMsg(ctx, "node deleted")
}

// BanNode 封禁节点
// @Summary Ban a node
// @Tags nodes
// @Accept json
// @Produce json
// @Param id path uint true "Node ID"
// @Success 200 {object} api.CommonResponse
// @Failure 400 {object} api.CommonResponse
// @Failure 404 {object} api.CommonResponse
// @Param body body dto.UpdateNodeStatusCommand false "Optional reason"
// @Failure 409 {object} api.CommonResponse
// @Router /nodes/{id}/ban [post]
func (c *NodeController) BanNode(ctx *gin.Context) {
	cmd, ok := c.nodeStatusCommandFromParamOrBody(ctx)
	if !ok {
		return
	}
	if err := c.ns.BanNode(ctx.Request.Context(), service.UpdateNodeStatusCommand{
		NodeID: cmd.NodeID,
		Reason: cmd.Reason,
	}); err != nil {
		HandleError(ctx, err)
		return
	}
	SuccessMsg(ctx, "node banned")
}

// UnbanNode 解封节点
// @Summary Unban a node
// @Tags nodes
// @Accept json
// @Produce json
// @Param id path uint true "Node ID"
// @Success 200 {object} api.CommonResponse
// @Failure 400 {object} api.CommonResponse
// @Failure 404 {object} api.CommonResponse
// @Param body body dto.UpdateNodeStatusCommand false "Optional reason"
// @Failure 409 {object} api.CommonResponse
// @Router /nodes/{id}/unban [post]
func (c *NodeController) UnbanNode(ctx *gin.Context) {
	cmd, ok := c.nodeStatusCommandFromParamOrBody(ctx)
	if !ok {
		return
	}
	if err := c.ns.UnbanNode(ctx.Request.Context(), service.UpdateNodeStatusCommand{
		NodeID: cmd.NodeID,
		Reason: cmd.Reason,
	}); err != nil {
		HandleError(ctx, err)
		return
	}
	SuccessMsg(ctx, "node unbanned")
}

// ForceOfflineNode Force a normal or offline node offline
// @Summary Force a normal or offline node offline
// @Tags nodes
// @Accept json
// @Produce json
// @Param id path uint true "Node ID"
// @Param body body dto.UpdateNodeStatusCommand false "Optional reason"
// @Success 200 {object} api.CommonResponse
// @Failure 400 {object} api.CommonResponse
// @Failure 404 {object} api.CommonResponse
// @Failure 409 {object} api.CommonResponse
// @Router /nodes/{id}/force-offline [post]
func (c *NodeController) ForceOfflineNode(ctx *gin.Context) {
	cmd, ok := c.nodeStatusCommandFromParamOrBody(ctx)
	if !ok {
		return
	}
	if err := c.ns.ForceOfflineNode(ctx.Request.Context(), service.UpdateNodeStatusCommand{
		NodeID: cmd.NodeID,
		Reason: cmd.Reason,
	}); err != nil {
		HandleError(ctx, err)
		return
	}
	SuccessMsg(ctx, "node forced offline")
}

// RestoreOnlineNode Restore a forced-offline node
// @Summary Restore a forced-offline node
// @Tags nodes
// @Accept json
// @Produce json
// @Param id path uint true "Node ID"
// @Param body body dto.UpdateNodeStatusCommand false "Optional reason"
// @Success 200 {object} api.CommonResponse
// @Failure 400 {object} api.CommonResponse
// @Failure 404 {object} api.CommonResponse
// @Failure 409 {object} api.CommonResponse
// @Router /nodes/{id}/restore-online [post]
func (c *NodeController) RestoreOnlineNode(ctx *gin.Context) {
	cmd, ok := c.nodeStatusCommandFromParamOrBody(ctx)
	if !ok {
		return
	}
	if err := c.ns.RestoreOnlineNode(ctx.Request.Context(), service.UpdateNodeStatusCommand{
		NodeID: cmd.NodeID,
		Reason: cmd.Reason,
	}); err != nil {
		HandleError(ctx, err)
		return
	}
	SuccessMsg(ctx, "node restored online")
}

func (c *NodeController) nodeStatusCommandFromParamOrBody(ctx *gin.Context) (dto.UpdateNodeStatusCommand, bool) {
	var cmd dto.UpdateNodeStatusCommand
	if ctx.Request.ContentLength != 0 {
		if err := ctx.ShouldBindJSON(&cmd); err != nil {
			BadRequest(ctx, "invalid node status request")
			return cmd, false
		}
	}
	// Legacy routes take the ID in the body. A malformed path or a conflicting
	// ID must never silently redirect an explicit unban to a different node.
	if ctx.Param("id") != "" || ctx.Query("id") != "" {
		id, err := UintParamOrQuery(ctx, "id")
		if err != nil || id == 0 || cmd.NodeID != 0 && cmd.NodeID != id {
			BadRequest(ctx, "invalid or conflicting node id")
			return cmd, false
		}
		cmd.NodeID = id
	}
	if cmd.NodeID == 0 {
		BadRequest(ctx, "node_id is required")
		return cmd, false
	}
	return cmd, true
}

// CleanUnboundNode 清理无任何绑定的节点
// @Summary Delete nodes with no active bindings
// @Description Returns the number removed in data.deleted. Repeating this operation is safe.
// @Tags nodes
// @Accept json
// @Produce json
// @Success 200 {object} api.CommonResponse
// @Failure 400 {object} api.CommonResponse
// @Failure 500 {object} api.CommonResponse
// @Router /node-cleanups/unbound [delete]
func (c *NodeController) CleanUnboundNode(ctx *gin.Context) {
	deleted, err := c.ns.CleanUnboundNodeCount(ctx.Request.Context())
	if err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, gin.H{"deleted": deleted})
}

// UpdateNode 更新节点基础信息
// @Summary Update node
// @Tags nodes
// @Accept json
// @Produce json
// @Param id path uint true "Node ID"
// @Param body body dto.UpdateNodeCommand true "Update Node"
// @Success 200 {object} api.CommonResponse
// @Failure 400 {object} api.CommonResponse
// @Failure 404 {object} api.CommonResponse
// @Failure 500 {object} api.CommonResponse
// @Router /nodes/{id} [patch]
func (c *NodeController) UpdateNode(ctx *gin.Context) {
	var cmd dto.UpdateNodeCommand
	if err := ctx.ShouldBindJSON(&cmd); err != nil {
		BadRequest(ctx, err.Error())
		return
	}
	if id, err := UintParamOrQuery(ctx, "id"); err == nil {
		cmd.ID = id
	}
	if cmd.ID == 0 {
		BadRequest(ctx, "id is required")
		return
	}

	data, err := c.ns.UpdateNode(ctx.Request.Context(), service.UpdateNodeCommand{
		ID:         cmd.ID,
		DeviceCode: cmd.DeviceCode,
		Metadata:   cmd.Metadata,
	})
	if err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, data)
}
