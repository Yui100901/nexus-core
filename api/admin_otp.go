package api

import (
	"net/http"
	"time"

	"nexus-core/domain/service"

	"github.com/gin-gonic/gin"
)

func (u *adminUser) requireOTP(c *gin.Context, rt *service.Runtime, now time.Time) bool {
	codes := c.Request.Header.Values("X-Nexus-OTP")
	if len(codes) != 1 || len(codes[0]) != 6 || len(u.seed) == 0 {
		Forbidden(c, "需要六位动态验证码")
		return false
	}
	result, err := rt.VerifyAdminOTP(c.Request.Context(), u.seed, codes[0], now)
	switch {
	case err != nil:
		JSON(c, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "无法验证动态验证码", nil)
	case result == service.OTPThrottled:
		JSON(c, http.StatusTooManyRequests, http.StatusTooManyRequests, "本分钟验证次数已用尽，请稍后重试", nil)
	case result == service.OTPVerified:
		return true
	default:
		Forbidden(c, "动态验证码无效或已使用，请输入新的验证码")
	}
	return false
}
