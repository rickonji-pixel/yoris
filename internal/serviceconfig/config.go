package serviceconfig

import (
	"e.coding.net/xverse-git/rickon-self/yoris/internal/contextmgr"
	"encoding/json"
	"fmt"
	"os"
)

type Model struct {
	APIKey  string `json:"api_key"`
	BaseURL string `json:"base_url"`
	Model   string `json:"model"`
}
type COS struct {
	Bucket    string `json:"bucket"`
	Region    string `json:"region"`
	SecretID  string `json:"secret_id"`
	SecretKey string `json:"secret_key"`
	Prefix    string `json:"prefix"`
}
type Config struct {
	Model          Model                `json:"model"`
	COS            COS                  `json:"cos"`
	Context        contextmgr.Config    `json:"context"`
	SessionArchive SessionArchiveConfig `json:"session_archive"`
}

// MaxBytes is a rollover target. A single message always stays in one segment.
type SessionArchiveConfig struct {
	MaxEntries    int `json:"max_entries"`
	MaxBytes      int `json:"max_bytes"`
	MaxAgeSeconds int `json:"max_age_seconds"`
}

func (c SessionArchiveConfig) WithDefaults() SessionArchiveConfig {
	if c.MaxEntries == 0 {
		c.MaxEntries = 64
	}
	if c.MaxBytes == 0 {
		c.MaxBytes = 256 << 10
	}
	if c.MaxAgeSeconds == 0 {
		c.MaxAgeSeconds = 600
	}
	return c
}

func Load() (Config, error) {
	var c Config
	p := os.Getenv("HARNESS_CONFIG")
	explicit := p != ""
	if !explicit {
		p = "config/service.local.json"
	}
	b, e := os.ReadFile(p)
	if os.IsNotExist(e) && !explicit {
		return c, nil
	}
	if e != nil {
		return c, fmt.Errorf("service configuration unavailable: %w", e)
	}
	if e = json.Unmarshal(b, &c); e != nil {
		return c, fmt.Errorf("invalid service configuration")
	}
	a := c.SessionArchive.WithDefaults()
	if a.MaxEntries < 1 || a.MaxEntries > 4096 || a.MaxBytes < 1 || a.MaxBytes > 64<<20 || a.MaxAgeSeconds < 1 || a.MaxAgeSeconds > 86400 {
		return c, fmt.Errorf("invalid session_archive thresholds: max_entries must be 1..4096, max_bytes 1..67108864, max_age_seconds 1..86400")
	}
	return c, nil
}
