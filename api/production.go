package api

import (
	"errors"
	"os"

	"nexus-core/global"
)

// ValidateProductionAdmin runs before any database initialization. These
// checks ensure a usable Bearer value, not the entropy of an operator secret.
func ValidateProductionAdmin() error {
	if _, ok := os.LookupEnv("NEXUS_ADMIN_USERS_FILE"); ok {
		return ValidateAdminUsers()
	}
	token := os.Getenv("NEXUS_ADMIN_TOKEN")
	valid := len(token) >= 32
	for _, c := range token {
		if c < '!' || c > '~' {
			valid = false
		}
	}
	if !valid {
		return errors.New("production requires NEXUS_ADMIN_TOKEN with at least 32 visible ASCII characters")
	}
	return nil
}

func ValidateProductionMQTT(c *global.Config) error {
	if c.MQTTAccess.Enabled {
		access := c.MQTTAccess
		if err := validateMQTTAccess(&access); err != nil {
			return err
		}
	}
	if c.MQTT.BrokerURL != "" && (c.MQTT.Username == "" || c.MQTT.Password == "") {
		return errors.New("production MQTT control requires broker credentials")
	}
	return nil
}
