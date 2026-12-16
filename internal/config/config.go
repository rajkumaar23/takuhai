// Package config loads Takuhai's configuration from environment variables.
//
// Every knob has a sane default; nothing is required except a writable
// database path. Secrets ride in env vars (or a Kubernetes Secret) — never
// in the repo.
package config

import (
	"os"
	"strconv"
	"strings"
)

// Config is the fully-resolved application configuration.
type Config struct {
	DBPath string
	Host   string
	Port   int

	// IMAP ingestion (read-only mailbox polling).
	IMAPHost     string
	IMAPPort     int
	IMAPUser     string
	IMAPPass     string
	IMAPMailbox  string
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
}

// Load reads the configuration from the environment.
func Load() *Config {
	return &Config{
		DBPath:            env("TAKUHAI_DB", "/data/takuhai.db"),
		Host:              env("TAKUHAI_HOST", "0.0.0.0"),
		Port:              envInt("TAKUHAI_PORT", 8080),
		IMAPHost:          env("IMAP_HOST", ""),
		IMAPPort:          envInt("IMAP_PORT", 993),
		IMAPUser:          env("IMAP_USER", ""),
		IMAPPass:          env("IMAP_PASS", ""),
		IMAPMailbox:       env("IMAP_MAILBOX", "INBOX"),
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
	}
}

// LLMConfigured reports whether AI email parsing is enabled.
func (c *Config) LLMConfigured() bool {
	return c.LLMBaseURL != "" && c.LLMModel != ""
}

// IMAPConfigured reports whether mailbox ingestion can run.
func (c *Config) IMAPConfigured() bool {
	return c.IMAPHost != "" && c.IMAPUser != "" && c.IMAPPass != ""
}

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
		"imap_host":       c.IMAPHost,
		"imap_user":       c.IMAPUser,
		"imap_mailbox":    c.IMAPMailbox,
		"imap_configured": c.IMAPConfigured(),
		"poll_minutes":    c.PollMinutes,
		"lookback_days":   c.LookbackDays,
		"archive_hours":   c.ArchiveHours,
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
