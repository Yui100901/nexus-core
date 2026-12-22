package api

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"gorm.io/gorm"
	"nexus-core/persistence/model"
)

// RFC 6238 / 4226, SHA-1 for authenticator compatibility, 30 s, six digits.
func totpCode(seed []byte, step int64) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step))
	h := hmac.New(sha1.New, seed)
	h.Write(counter[:])
	digest := h.Sum(nil)
	offset := digest[len(digest)-1] & 15
	code := binary.BigEndian.Uint32(digest[offset:]) & 0x7fffffff
	return fmt.Sprintf("%06d", code%1000000)
}

func (u *adminUser) requireOTP(c *gin.Context, database *gorm.DB, now time.Time) bool {
	codes := c.Request.Header.Values("X-Nexus-OTP")
	if len(codes) != 1 || len(codes[0]) != 6 || len(u.seed) == 0 {
		Forbidden(c, "需要六位动态验证码")
		return false
	}
	unavailable := func() bool {
		JSON(c, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "无法验证动态验证码", nil)
		return false
	}
	if database == nil {
		return unavailable()
	}
	db := database.WithContext(c.Request.Context())
	id := sha256.Sum256(u.seed)
	key := hex.EncodeToString(id[:])
	// Reserve one attempt atomically before verifying. A new process, second
	// connection, or changed account name must not reset the attempt budget.
	res := db.Exec(`INSERT INTO admin_otp (key_id, window, attempts) VALUES (?, ?, 1)
		ON CONFLICT(key_id) DO UPDATE SET
		    attempts = CASE WHEN window < excluded.window THEN 1 ELSE attempts + 1 END,
		    window = excluded.window
		WHERE window < excluded.window OR (window = excluded.window AND attempts < 5)`, key, now.Unix()/60)
	if res.Error != nil {
		return unavailable()
	}
	if res.RowsAffected != 1 {
		JSON(c, http.StatusTooManyRequests, http.StatusTooManyRequests, "本分钟验证次数已用尽，请稍后重试", nil)
		return false
	}
	// Accept at most one preceding interval for network delay. Grant only
	// after a committed, monotone compare-and-swap. Never refund on failure.
	step := now.Unix() / 30
	match := int64(0)
	for _, candidate := range []int64{step - 1, step} {
		if subtle.ConstantTimeCompare([]byte(codes[0]), []byte(totpCode(u.seed, candidate))) == 1 {
			match = candidate
		}
	}
	if match > 0 {
		claim := db.Model(&model.AdminOTP{}).Where("key_id = ? AND last_step < ?", key, match).Update("last_step", match)
		if claim.Error != nil {
			return unavailable()
		}
		if claim.RowsAffected == 1 {
			return true
		}
	}
	Forbidden(c, "动态验证码无效或已使用，请输入新的验证码")
	return false
}
