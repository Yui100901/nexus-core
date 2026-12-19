package api

import (
	"fmt"
	"net/http"

	"nexus-core/domain/service"

	"github.com/gin-gonic/gin"
)

// PreviewLicenseCleanup prepares a bounded archive batch without changing licenses.
// @Summary Preview expired licenses and optionally revoked licenses before a cutoff
// @Description Choose product_id or explicitly opt in to all_products. Uses expiry or, for revoked licenses, last update strictly before cutoff. Revoked licenses are excluded by default. Up to 500 licenses per batch. Preview expires in 15 minutes.
// @Tags licenses
// @Accept json
// @Produce json
// @Param options body service.LicenseCleanupOptions true "Scope and RFC3339 cutoff"
// @Success 200 {object} api.CommonResponse{data=service.LicenseCleanupPreview}
// @Failure 400 {object} api.CommonResponse
// @Failure 500 {object} api.CommonResponse
// @Router /license-cleanups/preview [post]
func (c *LicenseController) PreviewLicenseCleanup(ctx *gin.Context) {
	var cmd service.LicenseCleanupOptions
	if err := ctx.ShouldBindJSON(&cmd); err != nil {
		BadRequest(ctx, "invalid cleanup options")
		return
	}
	out, err := c.ls.PreviewLicenseCleanup(ctx.Request.Context(), cmd)
	if err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, out)
}

// CleanInvalidLicense archives a confirmed preview on both routes.
// @Summary Archive previewed expired and opted-in revoked licenses
// @Description Confirm a preview from POST /license-cleanups/preview. Rechecks scope and skips changed records. Archives are read-only. Neither renewal nor restoration is possible. Issue a new key and register again.
// @Tags licenses
// @Accept json
// @Produce json
// @Param confirmation body service.LicenseCleanupCommand true "preview_id and confirm=true"
// @Success 200 {object} api.CommonResponse{data=service.LicenseCleanupResult}
// @Failure 400 {object} api.CommonResponse
// @Failure 409 {object} api.CommonResponse
// @Failure 500 {object} api.CommonResponse{data=service.LicenseCleanupResult}
// @Router /license-cleanups/invalid [delete]
// @Router /license/cleanInvalidLicense [post]
func (c *LicenseController) CleanInvalidLicense(ctx *gin.Context) {
	var cmd service.LicenseCleanupCommand
	if err := ctx.ShouldBindJSON(&cmd); err != nil {
		BadRequest(ctx, "preview_id and confirm=true required")
		return
	}
	out, err := c.ls.CleanInvalidLicense(ctx.Request.Context(), cmd)
	if err != nil {
		if out != nil {
			JSON(ctx, http.StatusInternalServerError, CodeInternal,
				fmt.Sprintf("归档事务失败，已处理 0 条，跳过 %d 条，失败 %d 条", out.Skipped, out.Failed), out)
			return
		}
		HandleError(ctx, err)
		return
	}
	Success(ctx, out)
}

// ArchivedLicenses returns read-only license history, including earlier deletions.
// @Summary List archived licenses by original ID
// @Tags licenses
// @Produce json
// @Param license_id query uint false "Original license ID"
// @Param page query int false "Page"
// @Param page_size query int false "Page size"
// @Success 200 {object} api.CommonResponse{data=[]service.ArchivedLicense}
// @Failure 400 {object} api.CommonResponse
// @Failure 500 {object} api.CommonResponse
// @Router /license-cleanups/archived [get]
func (c *LicenseController) ArchivedLicenses(ctx *gin.Context) {
	page, err := PaginationQuery(ctx)
	if err != nil {
		BadRequest(ctx, err.Error())
		return
	}
	id, err := UintQuery(ctx, "license_id")
	if err != nil || (id != nil && *id == 0) {
		BadRequest(ctx, "invalid license_id")
		return
	}
	var filter uint
	if id != nil {
		filter = *id
	}
	out, err := c.ls.ArchivedLicenses(ctx.Request.Context(), filter, page.Offset, page.Limit)
	if err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, out)
}

// ArchivedLicenseRenewals returns the original operation records.
// @Summary List archived renewal operations by license ID
// @Description For audit events including renewals without operation_id use GET /audit-logs with resource_type=license and the original resource_id.
// @Tags licenses
// @Produce json
// @Param id path uint true "Original license ID"
// @Param page query int false "Page"
// @Param page_size query int false "Page size"
// @Success 200 {object} api.CommonResponse{data=[]service.ArchivedLicenseRenewal}
// @Failure 400 {object} api.CommonResponse
// @Failure 500 {object} api.CommonResponse
// @Router /license-cleanups/archived/{id}/renewals [get]
func (c *LicenseController) ArchivedLicenseRenewals(ctx *gin.Context) {
	id, err := UintParamOrQuery(ctx, "id")
	if err != nil || id == 0 {
		BadRequest(ctx, "invalid license_id")
		return
	}
	page, err := PaginationQuery(ctx)
	if err != nil {
		BadRequest(ctx, err.Error())
		return
	}
	out, err := c.ls.ArchivedLicenseRenewals(ctx.Request.Context(), id, page.Offset, page.Limit)
	if err != nil {
		HandleError(ctx, err)
		return
	}
	Success(ctx, out)
}
