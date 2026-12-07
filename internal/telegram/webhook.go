package telegram

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
)

const WebhookPath = "/webhook"

const (
	webhookSecretHeader   = "X-Telegram-Bot-Api-Secret-Token"
	webhookBodyLimit      = 1 << 20
	webhookCommandTimeout = 10 * time.Second
)

// LoadWebhookSecret stores a stable secret next to the SQLite database.
func LoadWebhookSecret(dbPath string) (string, error) {
	dbPath, _, _ = strings.Cut(dbPath, "?")
	path := dbPath + ".webhook-secret"
	secret, err := readWebhookSecret(path)
	if !errors.Is(err, os.ErrNotExist) {
		return secret, err
	}

	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return "", err
	}
	secret = base64.RawURLEncoding.EncodeToString(key[:])
	file, err := os.CreateTemp(filepath.Dir(path), ".webhook-secret-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	if _, err := file.WriteString(secret); err != nil {
		_ = file.Close()
		return "", err
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return "", err
	}
	// Publish the completed file atomically without replacing another process's key.
	if err := os.Link(file.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return readWebhookSecret(path)
		}
		return "", err
	}
	return secret, nil
}

func readWebhookSecret(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return "", errors.New("webhook secret must be a regular file with mode 0600")
	}
	value, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(string(value))
	if err != nil || len(raw) != 32 || string(value) != base64.RawURLEncoding.EncodeToString(raw) {
		return "", errors.New("invalid stored webhook secret")
	}
	return string(value), nil
}

func WebhookHandler(secret string, process func(context.Context, *models.Update) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Values(webhookSecretHeader)
		if secret == "" || len(header) != 1 || subtle.ConstantTimeCompare([]byte(header[0]), []byte(secret)) != 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}

		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, webhookBodyLimit))
		if err != nil {
			var sizeErr *http.MaxBytesError
			if errors.As(err, &sizeErr) {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var update *models.Update
		if err := json.Unmarshal(body, &update); err != nil || update == nil || update.ID <= 0 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), webhookCommandTimeout)
		defer cancel()
		if err := process(ctx, update); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}
}
