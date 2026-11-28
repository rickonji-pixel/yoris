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
	Model   Model             `json:"model"`
	COS     COS               `json:"cos"`
	Context contextmgr.Config `json:"context"`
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
	return c, nil
}
