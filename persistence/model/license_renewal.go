package model

import "time"

// LicenseRenewal 保存已提交的幂等操作，历史审计清理不影响重复请求的识别。
type LicenseRenewal struct {
	LicenseID   uint   `gorm:"primaryKey;autoIncrement:false"`
	OperationID string `gorm:"primaryKey;size:128"`
	ExtraHours  int    `gorm:"not null"`
	CreatedAt   time.Time
}

func (LicenseRenewal) TableName() string {
	return "license_renewal"
}
