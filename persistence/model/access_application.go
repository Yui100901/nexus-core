package model

// AccessApplication exists only for products that require proof of possession.
// Only public material is stored in SQLite. No implicit downgrade on key loss.
type AccessApplication struct {
	ProductID     uint   `gorm:"primaryKey;autoIncrement:false"`
	AppKey        string `gorm:"size:32;uniqueIndex;not null"`
	SigningKey    string `gorm:"not null"`
	EncryptionKey string `gorm:"not null"`
}

func (AccessApplication) TableName() string { return "access_application" }

// An indexed replay window shared by every protocol and process.
type AccessNonce struct {
	ID      string `gorm:"size:65;primaryKey"`
	Expires int64  `gorm:"index;not null"`
}

func (AccessNonce) TableName() string { return "access_nonce" }
