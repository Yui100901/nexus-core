package model

import "time"

//
// @Author yfy2001
// @Date 2026/1/16 10 16
//

// License 许可
type License struct {
	BaseModel
	LifecycleVersion uint64     `gorm:"not null;default:0"`                              // 激活、续期、功能变更、吊销和恢复共用的乐观锁版本
	ProductID        uint       `gorm:"index;not null"`                                  // 产品id
	LicenseKey       string     `json:"-" gorm:"uniqueIndex;type:varchar(255);not null"` // 注册码
	ValidityHours    int        `gorm:"type:int;not null"`                               // 有效时长（小时）
	ActivatedAt      *time.Time `gorm:"type:datetime"`                                   // 激活时间
	ExpiredAt        *time.Time `gorm:"type:datetime"`                                   // 过期时间
	Status           int        `gorm:"type:int;index;not null;default:0"`               // 状态：0未激活，1激活，2过期，3吊销
	MaxNodes         int        `gorm:"type:int;not null;default:0"`                     // 最大节点数 (0 = 不限制)
	CurrentNodeCount int        `gorm:"type:int;not null;default:0"`                     // 当前绑定数量
	MaxConcurrent    int        `gorm:"type:int;not null;default:0"`                     // 并发限制 (0 = 不限制)
	FeatureMask      string     `gorm:"type:varchar(255)"`                               // 客户端功能权益，与远控服务范围相互独立
	ServiceScopeMode string     `gorm:"size:16;not null;default:''"`                     // 空值沿用存量范围规则，显式值 all、allowlist、none
	Remark           *string    `gorm:"type:text"`                                       // 备注
}

func (License) TableName() string {
	return "license"
}
