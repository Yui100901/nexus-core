package entity

import (
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

//
// @Author yfy2001
// @Date 2026/1/16 15 42
//

// LicenseStatus 定义许可证状态枚举类型
type LicenseStatus int

const (
	StatusInactive LicenseStatus = iota // 0 未激活
	StatusActive                        // 1 已激活
	StatusExpired                       // 2 已过期
	StatusRevoked                       // 3 已吊销
)

// License 表示许可证领域的核心实体
// 包含许可证的基本信息、激活状态、有效期和授权范围
type License struct {
	ID               uint
	LifecycleVersion uint64        // 从数据库读取的授权版本
	ProductID        uint          // 产品id
	LicenseKey       string        `json:"-"` // 许可证密钥，用于客户端验证
	ValidityHours    int           // 有效时长（小时），从激活时刻开始计算
	IssuedAt         time.Time     // 颁发时间，许可证创建时设置
	ActivatedAt      *time.Time    // 激活时间，首次激活时设置
	ExpiredAt        *time.Time    // 过期时间，基于激活时间和有效时长计算
	Status           LicenseStatus // 许可证状态
	Remark           *string       // 备注信息
	MaxNodes         int           // 最大节点数 (0 = 不限制)
	CurrentNodeCount int           // 当前绑定数量
	MaxConcurrent    int           // 并发限制 (0 = 不限制)
	FeatureMask      string        // 功能模块掩码
}

// At derives the visible status from the stored state and a single instant.
// The deadline itself is included in the status filter. Admission leases have
// a separate exclusive deadline so they cannot be revived on renewal.
func (s LicenseStatus) At(now time.Time, expires *time.Time) LicenseStatus {
	switch s {
	case StatusInactive, StatusRevoked:
		return s
	case StatusActive, StatusExpired:
		if expires != nil && now.After(*expires) {
			return StatusExpired
		}
		return StatusActive
	default:
		return StatusInactive
	}
}

func (l *License) CalculateStatus(now time.Time) LicenseStatus {
	return l.Status.At(now, l.ExpiredAt)
}

// LeaseEnded reports when pre-renewal seats must be discarded.
func (l *License) LeaseEnded(now time.Time) bool {
	return l.ExpiredAt != nil && !l.ExpiredAt.After(now)
}

// IsActive 检查许可证是否处于激活状态
func (l *License) IsActive() bool {
	return l.CalculateStatus(time.Now()) == StatusActive
}

// Activate 激活许可证
// 将许可证从未激活状态转为激活状态，并设置激活时间和过期时间
// 修改ActivatedAt、ExpiredAt、Status字段
func (l *License) Activate(now time.Time) bool {
	if l.Status != StatusInactive {
		return false
	}
	if l.ValidityHours <= 0 {
		return false
	}

	if l.ActivatedAt == nil {
		l.ActivatedAt = &now
	}

	expired := now.Add(time.Duration(l.ValidityHours) * time.Hour)
	l.ExpiredAt = &expired
	l.Status = StatusActive
	return true
}

// Renew 续期或缩短许可证
// 根据 extraHours 参数增加或减少许可证的有效期
// 修改字段ValidityHours
// 可能修改字段ExpiredAt，Status
func (l *License) Renew(now time.Time, extraHours int) {
	if l.Status == StatusRevoked {
		return
	}
	l.ValidityHours += extraHours
	if l.ValidityHours < 0 {
		l.ValidityHours = 0
	}

	//如果未激活则状态不变
	if l.Status == StatusInactive {
		return
	}

	base := now
	if l.ExpiredAt != nil && !now.After(*l.ExpiredAt) {
		base = *l.ExpiredAt
	}
	expired := base.Add(time.Duration(extraHours) * time.Hour)
	l.ExpiredAt = &expired

	l.Status = l.CalculateStatus(now)
}

// Revoke 吊销许可证
// 将许可证状态设置为已吊销，使其立即失效
func (l *License) Revoke() {
	l.Status = StatusRevoked
}

// Restore derives state from activation history without granting more time.
// A revoked license that was never activated remains inactive after restore.
func (l *License) Restore(now time.Time) bool {
	if l.Status != StatusRevoked {
		return false
	}
	l.Status = StatusInactive
	if l.ActivatedAt != nil {
		l.Status = StatusActive.At(now, l.ExpiredAt)
	}
	return true
}

// UnRevoke retains the clock-based entry point for existing callers.
func (l *License) UnRevoke() { l.Restore(time.Now()) }

// IsValid 是否有效
func (l *License) IsValid() bool {
	return l.CalculateStatus(time.Now()) == StatusActive
}

// ValidateNodeLimit 验证最大节点数限制
func (l *License) ValidateNodeLimit() bool {
	return validateLimit(l.MaxNodes, l.CurrentNodeCount)
}

// ValidateConcurrentLimit 验证最大并发数限制
func (l *License) ValidateConcurrentLimit(currentConcurrent int) bool {
	return validateLimit(l.MaxConcurrent, currentConcurrent)
}

// 通用限制验证函数
func validateLimit(limit, current int) bool {
	return limit == 0 || current < limit
}

// LicensePatch distinguishes omitted values from zero (unlimited) and
// explicit removal of a remark. Lifecycle fields cannot be patched.
type LicensePatch struct {
	MaxNodes      *int
	MaxConcurrent *int
	FeatureMask   *string
	Remark        *string
	ClearRemark   bool
}

func (l License) ValidateForIssue() error {
	if l.ProductID == 0 {
		return errors.New("product_id is required")
	}
	if l.ValidityHours <= 0 {
		return errors.New("validity_hours must be greater than 0")
	}
	return LicensePatch{MaxNodes: &l.MaxNodes, MaxConcurrent: &l.MaxConcurrent, FeatureMask: &l.FeatureMask}.Validate()
}

func (p LicensePatch) Validate() error {
	if p.MaxNodes != nil && *p.MaxNodes < 0 {
		return errors.New("max_nodes must be greater than or equal to 0")
	}
	if p.MaxConcurrent != nil && *p.MaxConcurrent < 0 {
		return errors.New("max_concurrent must be greater than or equal to 0")
	}
	if p.FeatureMask != nil {
		// The client interprets this value. Never trim or truncate the mask.
		mask := *p.FeatureMask
		if utf8.RuneCountInString(mask) > 255 || strings.TrimSpace(mask) != mask ||
			strings.ContainsRune(mask, utf8.RuneError) || strings.IndexFunc(mask, unicode.IsControl) >= 0 {
			return errors.New("feature_mask must contain at most 255 characters without surrounding whitespace, control or replacement characters")
		}
	}
	if p.ClearRemark && p.Remark != nil {
		return errors.New("cannot set and clear remark together")
	}
	if p == (LicensePatch{}) {
		return errors.New("at least one license field is required")
	}
	return nil
}
