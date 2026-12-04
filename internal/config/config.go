// Package config loads fastgateway bootstrap configuration.
package config

import (
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

type Config struct {
	FirstTokenTimeoutMS int    `yaml:"first_token_timeout_ms"`
	Listen              string `yaml:"listen"`                // proxy listen address, default :8080
	AdminListen         string `yaml:"admin_listen"`          // admin listen address, default same as Listen
	DBPath              string `yaml:"db_path"`               // default ./fastgateway.db
	MasterKey           string `yaml:"master_key"`            // base64 32-byte AES key; falls back to FASTGATEWAY_MASTER_KEY env, then generated file
	AdminPass           string `yaml:"admin_password"`        // initial admin password; set on first boot only
	BodyLimitMB         int    `yaml:"body_limit_mb"`         // default 16
	MaxInflight         int    `yaml:"max_inflight"`          // global active stream cap, default 2000
	EpMaxInflight       int    `yaml:"endpoint_max_inflight"` // per endpoint key cap, default 256
	UsageRetentionDays  int    `yaml:"usage_retention_days"`  // default 90
	RecentLogSize       int    `yaml:"recent_log_size"`       // in-memory request log size, default 1000, 0 disables
}

func Load(path string) (*Config, error) {
	c := &Config{
		Listen:              ":8080",
		FirstTokenTimeoutMS: 30000,
		DBPath:              "fastgateway.db",
		BodyLimitMB:         16,
		MaxInflight:         2000,
		EpMaxInflight:       256,
		UsageRetentionDays:  90,
		RecentLogSize:       1000,
	}
	data, err := os.ReadFile(path)
	if err == nil {
		if err := yaml.Unmarshal(data, c); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	// env overrides
	if v := os.Getenv("FASTGATEWAY_LISTEN"); v != "" {
		c.Listen = v
	}
	if v := os.Getenv("FASTGATEWAY_DB"); v != "" {
		c.DBPath = v
	}
	if v := os.Getenv("FASTGATEWAY_MASTER_KEY"); v != "" {
		c.MasterKey = v
	}
	if v := os.Getenv("FASTGATEWAY_ADMIN_PASSWORD"); v != "" {
		c.AdminPass = v
	}
	if c.AdminListen == "" {
		c.AdminListen = c.Listen
	}
	if c.Listen == c.AdminListen {
		// admin mounted on same process at /admin; that's the normal single-port mode
	}
	return c, nil
}
