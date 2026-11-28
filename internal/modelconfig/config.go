// Package modelconfig keeps the main agent and approval model on one configuration.
package modelconfig

import (
	"e.coding.net/xverse-git/rickon-self/yoris/internal/serviceconfig"
	"fmt"
	"net"
	"net/url"
	"os"
)

const DefaultModel = "ep-itcfepxk"
const DefaultBaseURL = "https://tokenhub.tencentmaas.com/v1"

type Config struct{ Key, BaseURL, Model string }

func Load() (Config, error) {
	cfg, err := serviceconfig.Load()
	if err != nil {
		return Config{}, err
	}
	if cfg.Model.APIKey != "" {
		return validate(Config{Key: cfg.Model.APIKey, BaseURL: cfg.Model.BaseURL, Model: cfg.Model.Model})
	}
	// Select a complete configuration source; never mix keys between providers.
	for _, names := range [][3]string{
		{"HARNESS_MODEL_API_KEY", "HARNESS_MODEL_BASE_URL", "HARNESS_MODEL"},
		{"OPENROUTER_API_KEY", "OPENROUTER_BASE_URL", "OPENROUTER_MODEL"},
		{"REVIEWER_API_KEY", "REVIEWER_BASE_URL", "REVIEWER_MODEL"},
	} {
		c := Config{Key: os.Getenv(names[0]), BaseURL: os.Getenv(names[1]), Model: os.Getenv(names[2])}
		if c.Key == "" {
			continue
		}
		return validate(c)
	}
	return Config{}, fmt.Errorf("HARNESS_MODEL_API_KEY missing; load the local model configuration")
}

func validate(c Config) (Config, error) {
	if c.BaseURL == "" {
		c.BaseURL = DefaultBaseURL
	}
	if c.Model == "" {
		c.Model = DefaultModel
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil {
		return Config{}, fmt.Errorf("invalid model base URL")
	}
	// Local test servers and local inference may use HTTP; remote providers must use TLS.
	ip := net.ParseIP(u.Hostname())
	localHTTP := u.Scheme == "http" && ip != nil && ip.IsLoopback()
	if (u.Scheme != "https" && !localHTTP) || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return Config{}, fmt.Errorf("model base URL requires HTTPS (or loopback HTTP), without credentials, query or fragment")
	}
	return c, nil
}
