package global

import (
	"errors"
	"io"
	"os"

	"gopkg.in/yaml.v3"
)

// LoadProductionConfig deliberately does not call LoadConfig. In particular
// a missing DB or port must never inherit the developer's SQLite defaults.
func LoadProductionConfig() (*Config, error) {
	f, err := os.Open("config-dev.yml")
	if err != nil {
		return nil, errors.New("production requires a readable config-dev.yml")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("production requires a regular config-dev.yml")
	}
	decoder := yaml.NewDecoder(f)
	decoder.KnownFields(true)
	c := &Config{
		MQTT:    MQTTConfig{PublishTimeoutSeconds: 5},
		Control: ControlConfig{DispatchTimeoutSeconds: 5, NodeOnlineTTLSeconds: 120},
	}
	// yaml errors may include credential values. Never propagate them to logs.
	if decoder.Decode(c) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid production config-dev.yml: require one YAML document with known fields")
	}
	if c.SwaggerEnabled || c.AutoOpenBrowser {
		return nil, errors.New("disable swagger_enabled and auto_open_browser in production")
	}
	if c.MQTT.PublishTimeoutSeconds <= 0 || c.Control.DispatchTimeoutSeconds <= 0 ||
		c.Control.DispatchMaxRetries < 0 || c.Control.NodeOnlineTTLSeconds <= 0 {
		return nil, errors.New("invalid MQTT or control timeout/retry configuration")
	}
	if c.DBConfig == nil || c.DBConfig.DefaultDBName == "" || len(c.DBConfig.ConnectList) != 1 {
		return nil, errors.New("production requires one named SQLite database and default_db_name")
	}
	db := c.DBConfig.ConnectList[0]
	if db.DBType != "sqlite" || db.Name != c.DBConfig.DefaultDBName ||
		(db.MaxOpenConns != nil && *db.MaxOpenConns != 1) ||
		(db.MaxIdleConns != nil && *db.MaxIdleConns != 1) ||
		(db.ConnMaxLifetimeMinutes != nil && *db.ConnMaxLifetimeMinutes < 0) {
		return nil, errors.New("production requires matching database names and single-connection SQLite")
	}
	cfg = c
	return c, nil
}
