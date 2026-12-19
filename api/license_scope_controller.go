package api

import (
	"encoding/json"
	"io"

	"nexus-core/domain/service"

	"github.com/gin-gonic/gin"
)

// GetServiceScope lists applicable services and the current license selection.
// @Summary Get license control service scope (admin only)
// @Tags licenses
// @Produce json
// @Param id path uint true "License ID"
// @Success 200 {object} api.CommonResponse{data=service.LicenseServiceScopeData}
// @Failure 400,401,403,404,500 {object} api.CommonResponse
// @Router /licenses/{id}/service-scope [get]
func (c *LicenseController) GetServiceScope(ctx *gin.Context) {
	id, err := UintParamOrQuery(ctx, "id")
	if err != nil || id == 0 {
		BadRequest(ctx, "invalid license id")
		return
	}
	data, err := c.ls.GetServiceScope(ctx.Request.Context(), id)
	if err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, data)
}

// ReplaceServiceScope replaces membership in a single audited transaction.
// @Summary Replace license control service scope (admin only)
// @Description An empty allowlist becomes none. Only explicit all removes restrictions.
// @Tags licenses
// @Accept json
// @Produce json
// @Param id path uint true "License ID"
// @Param body body service.ServiceScopeSelection true "Control service selection"
// @Success 200 {object} api.CommonResponse{data=service.LicenseServiceScopeData}
// @Failure 400,401,403,404,500 {object} api.CommonResponse
// @Router /licenses/{id}/service-scope [put]
func (c *LicenseController) ReplaceServiceScope(ctx *gin.Context) {
	id, err := UintParamOrQuery(ctx, "id")
	if err != nil || id == 0 {
		BadRequest(ctx, "invalid license id")
		return
	}
	var selection service.ServiceScopeSelection
	decoder := json.NewDecoder(ctx.Request.Body)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&selection) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		BadRequest(ctx, "invalid service scope")
		return
	}
	data, err := c.ls.ReplaceServiceScope(ctx.Request.Context(), id, selection)
	if err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, data)
}
