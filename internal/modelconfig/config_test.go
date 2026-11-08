package modelconfig

import "testing"

func clearConfig(t *testing.T) {
	t.Helper()
	for _, name := range []string{"HARNESS_MODEL_API_KEY", "HARNESS_MODEL_BASE_URL", "HARNESS_MODEL", "OPENROUTER_API_KEY", "OPENROUTER_BASE_URL", "OPENROUTER_MODEL", "REVIEWER_API_KEY", "REVIEWER_BASE_URL", "REVIEWER_MODEL"} {
		t.Setenv(name, "")
	}
}

func TestUnifiedConfigWins(t *testing.T) {
	clearConfig(t)
	t.Setenv("HARNESS_MODEL_API_KEY", "canonical-test-key")
	t.Setenv("OPENROUTER_API_KEY", "old-test-key")
	t.Setenv("OPENROUTER_BASE_URL", "https://other.example/v1")
	t.Setenv("REVIEWER_MODEL", "old-reviewer")
	c, err := Load()
	if err != nil || c.Key != "canonical-test-key" || c.BaseURL != DefaultBaseURL || c.Model != DefaultModel {
		t.Fatal("unified config must win without mixing legacy fields", err)
	}
}

func TestLegacyConfigAndInvalidEndpoint(t *testing.T) {
	clearConfig(t)
	if _, err := Load(); err == nil {
		t.Fatal("missing key accepted")
	}
	t.Setenv("REVIEWER_API_KEY", "legacy-test-key")
	t.Setenv("REVIEWER_BASE_URL", "https://review.example/v1")
	t.Setenv("REVIEWER_MODEL", "legacy-model")
	c, err := Load()
	if err != nil || c.BaseURL != "https://review.example/v1" || c.Model != "legacy-model" {
		t.Fatal("legacy config not preserved", err)
	}
	for _, endpoint := range []string{"http://example.com", "https://user:pass@example.com", "https://example.com?secret=x", "https://example.com#x"} {
		t.Setenv("REVIEWER_BASE_URL", endpoint)
		if _, err := Load(); err == nil {
			t.Fatal("invalid endpoint accepted")
		}
	}
}
