package model

// One row per authenticator, shared by all processes. No seed or code is stored.
type AdminOTP struct {
	KeyID    string `gorm:"primaryKey;size:64"`
	LastStep int64  `gorm:"not null;default:0"`
	Window   int64  `gorm:"not null"`
	Attempts int    `gorm:"not null"`
}

func (AdminOTP) TableName() string { return "admin_otp" }
