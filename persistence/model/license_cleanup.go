package model

import (
	"time"

	"gorm.io/datatypes"
)

// LicenseCleanupPreview keeps the approved scope server-side, including across
// restarts. The short-lived snapshot contains no keys or binding credentials.
type LicenseCleanupPreview struct {
	ID         string    `gorm:"primaryKey;size:36"`
	Operator   string    `gorm:"not null;size:128"`
	ExpiresAt  time.Time `gorm:"not null;index"`
	ExecutedAt *time.Time
	Snapshot   datatypes.JSON `gorm:"not null"`
}

func (LicenseCleanupPreview) TableName() string { return "license_cleanup_preview" }
