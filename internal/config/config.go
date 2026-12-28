package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	Version    = "v1.0.7"
	APIVersion = "v1"

	DefaultAddr        = ":8080"
	DefaultDataDir     = "./data"
	DefaultServerName  = "Click Ubuntu Server"
	DefaultMaxUploadMB = int64(50)
)

// Config holds runtime configuration for click-server.
type Config struct {
	Addr        string
	DataDir     string
	ServerName  string
	PublicURL   string
	MaxUploadMB int64
}

// LoadFromEnv loads configuration from environment variables with defaults.
func LoadFromEnv() Config {
	cfg := Config{
		Addr:        DefaultAddr,
		DataDir:     DefaultDataDir,
		ServerName:  DefaultServerName,
		MaxUploadMB: DefaultMaxUploadMB,
	}

	if v := strings.TrimSpace(os.Getenv("CLICK_ADDR")); v != "" {
		cfg.Addr = v
	}
	if v := strings.TrimSpace(os.Getenv("CLICK_DATA_DIR")); v != "" {
		cfg.DataDir = v
	}
	if v := strings.TrimSpace(os.Getenv("CLICK_SERVER_NAME")); v != "" {
		cfg.ServerName = v
	}
	if v := strings.TrimSpace(os.Getenv("CLICK_PUBLIC_URL")); v != "" {
		cfg.PublicURL = strings.TrimRight(v, "/")
	}
	if v := strings.TrimSpace(os.Getenv("CLICK_MAX_UPLOAD_MB")); v != "" {
		if parsed, err := strconv.ParseInt(v, 10, 64); err == nil && parsed > 0 {
			cfg.MaxUploadMB = parsed
		}
	}

	return cfg
}

// NormalizePublicURL trims, strips trailing slashes, and validates optional http(s) public URL.
func NormalizePublicURL(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", nil
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid public url %q: %w", raw, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("invalid public url %q: must start with http:// or https://", raw)
	}
	return trimmed, nil
}

// MaxUploadBytes returns the maximum allowed upload size in bytes.
func (c Config) MaxUploadBytes() int64 {
	if c.MaxUploadMB <= 0 {
		return DefaultMaxUploadMB * 1024 * 1024
	}
	return c.MaxUploadMB * 1024 * 1024
}

// ResolveDataDir returns the absolute path to the configured data directory.
func (c Config) ResolveDataDir() (string, error) {
	dir := strings.TrimSpace(c.DataDir)
	if dir == "" {
		dir = DefaultDataDir
	}
	return filepath.Abs(dir)
}
