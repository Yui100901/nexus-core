package base

import (
	"os"

	"nexus-core/persistence/licensekey"

	"gorm.io/gorm"
)

// EnableLicenseHMAC must succeed before serving or scheduling database work.
func EnableLicenseHMAC(db *gorm.DB) error {
	path := os.Getenv("NEXUS_LICENSE_HMAC_FILE")
	if path == "" {
		path = "data/license-hmac.key"
	}
	return licensekey.Enable(db, path)
}
