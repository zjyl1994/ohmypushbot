package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Config holds runtime settings for the HTTP service and Telegram bot.
type Config struct {
	Token          string
	Addr           string
	BaseURL        string
	DBPath         string
	WebhookEnabled bool
}

// Load reads environment settings and the optional systemd bot credential.
func Load() (Config, error) {
	token := strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN"))
	if dir := os.Getenv("CREDENTIALS_DIRECTORY"); dir != "" {
		data, err := os.ReadFile(filepath.Join(dir, "telegram-bot-token"))
		if err == nil {
			token = strings.TrimSpace(string(data))
		} else if !errors.Is(err, os.ErrNotExist) {
			return Config{}, fmt.Errorf("read Telegram bot credential: %w", err)
		}
	}
	if token == "" {
		return Config{}, errors.New("TELEGRAM_BOT_TOKEN or telegram-bot-token credential is required")
	}

	addr := strings.TrimSpace(os.Getenv("WEB_ADDR"))
	if addr == "" {
		addr = "127.0.0.1:8000"
	}
	baseURL := strings.TrimSpace(os.Getenv("PUSH_BASE_URL"))
	if baseURL == "" {
		baseURL = addr
	}
	if !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		baseURL = "http://" + baseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")

	webhookEnabled := parseEnvBool(os.Getenv("WEBHOOK_ENABLED"))
	if webhookEnabled {
		u, err := url.Parse(baseURL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
			u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
			return Config{}, errors.New("webhook mode requires an HTTPS PUSH_BASE_URL without credentials, query, or fragment")
		}
	}

	dbPath := strings.TrimSpace(os.Getenv("SQLITE_PATH"))
	if dbPath == "" {
		stateDir, _, _ := strings.Cut(os.Getenv("STATE_DIRECTORY"), ":")
		dbPath = filepath.Join(stateDir, "ohmypushbot.db")
	}
	return Config{
		Token:          token,
		Addr:           addr,
		BaseURL:        baseURL,
		DBPath:         dbPath,
		WebhookEnabled: webhookEnabled,
	}, nil
}

func parseEnvBool(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "y", "on":
		return true
	default:
		return false
	}
}
