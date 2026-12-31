package config_test

import (
	"os"
	"testing"

	"github.com/drujensen/calorie-count/internal/config"
)

func TestLoad_Defaults(t *testing.T) {
	// Ensure env vars are unset so we test defaults.
	for _, key := range []string{"PORT", "ENV", "DATABASE_PATH", "AI_BASE_URL", "AI_MODEL", "AI_API_KEY", "DEEPSEEK_API_KEY", "OPENAI_API_KEY"} {
		t.Setenv(key, "")
		os.Unsetenv(key) //nolint:errcheck
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	tests := []struct {
		name string
		got  string
		want string
	}{
		{"Port", cfg.Port, "8080"},
		{"Env", cfg.Env, "development"},
		{"DatabasePath", cfg.DatabasePath, "./calorie-count.db"},
		{"AIBaseURL", cfg.AIBaseURL, "https://api.deepseek.com"},
		{"AIModel", cfg.AIModel, "deepseek-flash"},
		{"AIAPIKey", cfg.AIAPIKey, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.want {
				t.Errorf("got %q, want %q", tt.got, tt.want)
			}
		})
	}
}

func TestLoad_EnvOverrides(t *testing.T) {
	os.Unsetenv("DEEPSEEK_API_KEY") //nolint:errcheck
	os.Unsetenv("OPENAI_API_KEY")   //nolint:errcheck
	t.Setenv("PORT", "9090")
	t.Setenv("ENV", "production")
	t.Setenv("DATABASE_PATH", "/data/app.db")
	t.Setenv("AI_BASE_URL", "http://remote:11434/v1")
	t.Setenv("AI_MODEL", "llama3-custom")
	t.Setenv("AI_API_KEY", "test-key-123")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	tests := []struct {
		name string
		got  string
		want string
	}{
		{"Port", cfg.Port, "9090"},
		{"Env", cfg.Env, "production"},
		{"DatabasePath", cfg.DatabasePath, "/data/app.db"},
		{"AIBaseURL", cfg.AIBaseURL, "http://remote:11434/v1"},
		{"AIModel", cfg.AIModel, "llama3-custom"},
		{"AIAPIKey", cfg.AIAPIKey, "test-key-123"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.got != tt.want {
				t.Errorf("got %q, want %q", tt.got, tt.want)
			}
		})
	}
}

func TestLoad_APIKeyFallsBackToProviderSpecificEnvVar(t *testing.T) {
	os.Unsetenv("AI_API_KEY")     //nolint:errcheck
	os.Unsetenv("OPENAI_API_KEY") //nolint:errcheck
	t.Setenv("DEEPSEEK_API_KEY", "deepseek-key-456")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	if cfg.AIAPIKey != "deepseek-key-456" {
		t.Errorf("AIAPIKey = %q, want fallback to DEEPSEEK_API_KEY value", cfg.AIAPIKey)
	}
}
