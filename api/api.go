package api

import (
	"errors"
	"fmt"
	"net/http"
	"nexus-core/domain/service"
	"strconv"

	"github.com/gin-gonic/gin"
)

//
// @Author yfy2001
// @Date 2026/2/28 09 58
//

// CommonResponse 定义统一的API响应格式
// 用于标准化接口返回的数据结构
type CommonResponse struct {
	Code      int         `json:"code"`                // 业务状态码
	Message   string      `json:"message"`             // 响应消息
	Data      interface{} `json:"data,omitempty"`      // 响应数据，可选
	Reason    string      `json:"reason,omitempty"`    // 注册或心跳失败时的稳定原因
	Retryable *bool       `json:"retryable,omitempty"` // 能否在退避后重试，重试期间无使用授权
}

// APIResponse 兼容历史 swagger 注释中使用的 APIResponse 名称，避免文档与代码不一致
// 采用类型别名方式保持向后兼容，同时不破坏现有逻辑
type APIResponse = CommonResponse

const (
	CodeOK         = 200 // 成功状态码
	CodeBadRequest = 400 // 请求错误状态码
	CodeForbidden  = 403 // 权限不足状态码
	CodeNotFound   = 404 // 未找到状态码
	CodeConflict   = 409 // 状态冲突状态码
	CodeInternal   = 500 // 内部错误状态码
)

// JSON 发送自定义响应
// 根据指定的HTTP状态码、业务码、消息和数据构造响应
func JSON(ctx *gin.Context, httpStatus int, code int, message string, data interface{}) {
	ctx.JSON(httpStatus, CommonResponse{
		Code:    code,
		Message: message,
		Data:    data,
	})
}

// Success 返回成功响应并包含数据
func Success(ctx *gin.Context, data interface{}) {
	JSON(ctx, http.StatusOK, CodeOK, "ok", data)
}

// SuccessMsg 返回成功响应但仅包含消息
func SuccessMsg(ctx *gin.Context, message string) {
	JSON(ctx, http.StatusOK, CodeOK, message, nil)
}

// BadRequest 返回400错误响应
func BadRequest(ctx *gin.Context, message string) {
	JSON(ctx, http.StatusBadRequest, CodeBadRequest, message, nil)
}

// Forbidden 返回403错误响应
func Forbidden(ctx *gin.Context, message string) {
	JSON(ctx, http.StatusForbidden, CodeForbidden, message, nil)
}

// NotFound 返回404错误响应
func NotFound(ctx *gin.Context, message string) {
	JSON(ctx, http.StatusNotFound, CodeNotFound, message, nil)
}

// Conflict 返回409错误响应
func Conflict(ctx *gin.Context, message string) {
	JSON(ctx, http.StatusConflict, CodeConflict, message, nil)
}

// InternalError 返回500错误响应
func InternalError(ctx *gin.Context, message string) {
	JSON(ctx, http.StatusInternalServerError, CodeInternal, message, nil)
}

// HandleError 将 service 层业务错误统一映射为 HTTP 响应。
func HandleError(ctx *gin.Context, err error) {
	if err == nil {
		return
	}
	res := serviceFailure(err)
	ctx.JSON(res.Code, res)
}

func serviceFailure(err error) CommonResponse {
	var code int
	switch service.ErrorKindOf(err) {
	case service.ErrorKindBadRequest:
		code = CodeBadRequest
	case service.ErrorKindNotFound:
		code = CodeNotFound
	case service.ErrorKindForbidden:
		code = CodeForbidden
	case service.ErrorKindConflict:
		code = CodeConflict
	default:
		// A database error may contain a credential or a bound SQL parameter.
		return CommonResponse{Code: CodeInternal, Message: "internal server error"}
	}
	return CommonResponse{Code: code, Message: err.Error()}
}

// Access failures expose retry policy without parsing human-readable messages.
// Deny by default: a new business error is terminal until explicitly classified.
func accessFailure(ctx *gin.Context, err error) {
	res := accessError(err)
	ctx.JSON(res.Code, res)
}

func accessError(err error) CommonResponse {
	res := serviceFailure(err)
	var app *service.AppError
	switch {
	case res.Code == CodeInternal:
		res.Reason = "service_unavailable"
	case errors.As(err, &app) && app.Reason != "":
		res.Reason = app.Reason
	default:
		res.Reason = string(service.ErrorKindOf(err))
	}
	retry := res.Reason == "service_unavailable" || res.Reason == "seat_limit_reached" || res.Reason == "registration_changed"
	res.Retryable = &retry
	return res
}

func UintParamOrQuery(ctx *gin.Context, name string) (uint, error) {
	value := ctx.Param(name)
	if value == "" {
		value = ctx.Query(name)
	}
	if value == "" {
		return 0, fmt.Errorf("%s is required", name)
	}
	parsed, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid %s", name)
	}
	return uint(parsed), nil
}
