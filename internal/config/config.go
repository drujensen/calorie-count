package config

import (
	"os"
)

// Config holds application configuration
type Config struct {
	Port         string
	Env          string
	DatabasePath string
	AIBaseURL    string
	AIAPIKey     string
	AIModel      string
}

// Load loads configuration from environment variables
func Load() (*Config, error) {
	return &Config{
		Port:         getEnv("PORT", "8080"),
		Env:          getEnv("ENV", "development"),
		DatabasePath: getEnv("DATABASE_PATH", "./calorie-count.db"),
		AIBaseURL:    getEnv("AI_BASE_URL", "https://api.deepseek.com"),
		AIAPIKey:     getAPIKey(),
		AIModel:      getEnv("AI_MODEL", "deepseek-flash"),
	}, nil
}

func getEnv(key, defaultValue string) string {
	value, exists := os.LookupEnv(key)
	if !exists {
		return defaultValue
	}
	return value
}

// getAPIKey reads the AI provider API key. AI_API_KEY is the generic name;
// well-known provider-specific env vars are checked as a convenience
// fallback so switching AI_BASE_URL/AI_MODEL to a different provider
// doesn't also require renaming an already-exported key.
func getAPIKey() string {
	for _, key := range []string{"AI_API_KEY", "DEEPSEEK_API_KEY", "OPENAI_API_KEY"} {
		if v := os.Getenv(key); v != "" {
			return v
		}
	}
	return ""
}
