// Package config loads Takuhai's configuration from environment variables.
//
// Every knob has a sane default; nothing is required except a writable
// database path. Secrets ride in env vars (or a Kubernetes Secret) — never
// in the repo.
package config

import (
	"encoding/base64"
	"encoding/hex"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/rajkumaar23/takuhai/internal/secret"
)

// Config is the fully-resolved application configuration.
type Config struct {
	DBPath string
	Host   string
	Port   int

	// Mailbox polling (read-only ingestion). Accounts live in the
	// profiles table; MailKey seals their passwords at rest. MailKey is
	// 32 bytes decoded from TAKUHAI_SECRET_KEY (hex or base64); nil
	// disables mailbox features entirely, and MailKeyError carries a
	// fatal parse failure the caller must fail the boot on.
	MailKey      []byte
	MailKeyError string
	PollMinutes  int
	LookbackDays int
	ArchiveHours int

	// Live carrier tracking.
	TrackEnabled      bool
	TrackPollMinutes  int
	USPSClientID      string
	USPSClientSecret  string
	FedexClientID     string
	FedexClientSecret string
	UpsClientID       string
	UpsClientSecret   string
	UpsBaseURL        string
	CamofoxURL        string // keyless UPS tracking service (empty = off)
	BraveCDPURL       string // user's trusted browser for FedEx (empty = off)

	// AI email parsing — an OpenAI-compatible chat endpoint. When BaseURL is
	// set, shipping emails are sent to the model to extract carrier / tracking
	// number / title; regex stays as the fast path and fallback.
	LLMBaseURL string
	LLMModel   string
	LLMKey     string
	// LLMDeadline caps one chat/completions call. The local inference
	// server queues behind other users; short clips kill thinking-model
	// runs and lose the verdict to regex fallback. Slow shared GPUs
	// legitimately need tens of minutes per queued run.
	LLMDeadline time.Duration
}

// Load reads the configuration from the environment.
func Load() *Config {
	c := &Config{
		DBPath:            env("TAKUHAI_DB", "/data/takuhai.db"),
		Host:              env("TAKUHAI_HOST", "0.0.0.0"),
		Port:              envInt("TAKUHAI_PORT", 8080),
		PollMinutes:       envInt("POLL_MINUTES", 5),
		LookbackDays:      envInt("LOOKBACK_DAYS", 30),
		ArchiveHours:      envInt("TAKUHAI_ARCHIVE_HOURS", 48),
		TrackEnabled:      envBool("TRACK_ENABLED", true),
		TrackPollMinutes:  envInt("TRACK_POLL_MINUTES", 30),
		USPSClientID:      env("USPS_CLIENT_ID", ""),
		USPSClientSecret:  env("USPS_CLIENT_SECRET", ""),
		FedexClientID:     env("FEDEX_CLIENT_ID", ""),
		FedexClientSecret: env("FEDEX_CLIENT_SECRET", ""),
		UpsClientID:       env("UPS_CLIENT_ID", ""),
		UpsClientSecret:   env("UPS_CLIENT_SECRET", ""),
		UpsBaseURL:        env("UPS_BASE_URL", "https://onlinetools.ups.com"),
		CamofoxURL:        env("CAMOFOX_URL", ""),
		BraveCDPURL:       env("BRAVE_CDP_URL", ""),
		LLMBaseURL:        env("TAKUHAI_LLM_BASE_URL", ""),
		LLMModel:          env("TAKUHAI_LLM_MODEL", ""),
		LLMKey:            env("TAKUHAI_LLM_KEY", ""),
		LLMDeadline:       time.Duration(envInt("TAKUHAI_LLM_DEADLINE", 900)) * time.Second,
	}
	c.MailKey, c.MailKeyError = parseMailKey()
	return c
}

// parseMailKey decodes TAKUHAI_SECRET_KEY — 32 random bytes as hex (64
// chars) or base64. Unset returns (nil, ""): mailbox features stay off.
// A set-but-malformed key returns an error the caller must fail the boot
// on — never fall back to storing credentials in the clear.
func parseMailKey() ([]byte, string) {
	raw := strings.TrimSpace(os.Getenv("TAKUHAI_SECRET_KEY"))
	if raw == "" {
		return nil, ""
	}
	if b, err := hex.DecodeString(raw); err == nil && len(b) == secret.KeySize {
		return b, ""
	}
	if b, err := base64.StdEncoding.DecodeString(raw); err == nil && len(b) == secret.KeySize {
		return b, ""
	}
	return nil, "TAKUHAI_SECRET_KEY must decode (hex or base64) to exactly 32 bytes"
}

// LLMConfigured reports whether AI email parsing is enabled.
func (c *Config) LLMConfigured() bool {
	return c.LLMBaseURL != "" && c.LLMModel != ""
}

// MailKeyConfigured reports whether the at-rest mailbox encryption key is
// loaded. Mailbox features (polling + mailbox setup) stay disabled without
// it — credentials are never stored unsealed.
func (c *Config) MailKeyConfigured() bool { return len(c.MailKey) == secret.KeySize }

// SafeDict is the config subset safe to expose via the API/UI (no secrets).
func (c *Config) SafeDict() map[string]any {
	providers := []string{}
	if (c.USPSClientID != "" && c.USPSClientSecret != "") || c.BraveCDPURL != "" {
		providers = append(providers, "usps")
	}
	if (c.FedexClientID != "" && c.FedexClientSecret != "") || c.BraveCDPURL != "" {
		providers = append(providers, "fedex")
	}
	if (c.UpsClientID != "" && c.UpsClientSecret != "") || c.BraveCDPURL != "" {
		providers = append(providers, "ups")
	}
	// OnTrac tracks through the keyless public JSON API — no credentials,
	// always available (mirrors ProvidersFor).
	providers = append(providers, "ontrac")
	return map[string]any{
		"mail_key_configured": c.MailKeyConfigured(),
		"poll_minutes":        c.PollMinutes,
		"lookback_days":       c.LookbackDays,
		"archive_hours":       c.ArchiveHours,
		"tracking": map[string]any{
			"enabled":      c.TrackEnabled,
			"poll_minutes": c.TrackPollMinutes,
			"providers":    providers,
		},
	}
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envBool(key string, def bool) bool {
	v := strings.ToLower(os.Getenv(key))
	switch v {
	case "":
		return def
	case "0", "false", "no":
		return false
	default:
		return true
	}
}
