package model

import "time"

//
// @Author yfy2001
// @Date 2026/1/30 13 57
//

// NodeLicenseBinding 节点绑定关系
type NodeLicenseBinding struct {
	BaseModel
	DevicePublic     string     `json:"-" gorm:"not null;default:''"`
	DeviceSerial     string     `json:"-" gorm:"not null;default:''"`
	RecoveryHash     string     `json:"-" gorm:"not null;default:''"`
	RecoveryUntil    int64      `json:"-" gorm:"not null;default:0"`
	SessionTokenHash string     `json:"-" gorm:"size:64;index"`
	SessionExpiresNS int64      `json:"-" gorm:"column:session_expires_ns;not null;default:0"`
	SeatStartedNS    int64      `json:"-" gorm:"not null;default:0"`
	SeatUntilNS      int64      `json:"-" gorm:"not null;default:0;index;index:idx_license_seat,priority:2"`
	SeatEpoch        uint64     `json:"-" gorm:"not null;default:0"`
	ControlTokenHash string     `json:"-" gorm:"size:64;index"`
	NodeID           uint       `gorm:"uniqueIndex:idx_node_license;index;not null"`                                   // 节点唯一标识 Node.ID
	LicenseID        uint       `gorm:"uniqueIndex:idx_node_license;index;index:idx_license_seat,priority:1;not null"` // 对应 License.ID
	ProductID        uint       `gorm:"index;not null;default:0"`                                                      // 关联产品
	Status           int        `gorm:"type:int;index;not null;default:0"`                                             // 状态：0未绑定，1已绑定
	IsBound          bool       `json:"-" gorm:"column:is_bound;not null;default:false"`                               // 兼容旧 SQLite 表，业务逻辑统一使用 Status
	BoundAt          *time.Time `gorm:"type:datetime"`                                                                 // 绑定时间
	UnboundAt        *time.Time `gorm:"type:datetime"`                                                                 // 解绑时间

	// License-wide sign-out persists independently for each device.
	LicenseForcedOffline bool `json:"-" gorm:"not null;default:false"`
}

func (NodeLicenseBinding) TableName() string {
	return "node_license_binding"
}
