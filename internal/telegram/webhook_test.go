package telegram

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"
)

func TestLoadWebhookSecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), "production.db")
	first, err := LoadWebhookSecret(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := LoadWebhookSecret(path)
	if err != nil || len(first) != 43 || second != first {
		t.Fatalf("secret was not reused: %v", err)
	}
	info, err := os.Stat(path + ".webhook-secret")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("secret mode = %o", info.Mode().Perm())
	}
}

func TestWebhookHandler(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		headers    []string
		status     int
	}{
		{name: "telegram update", body: `{"update_id":123}`, headers: []string{"test-secret"}, status: 200},
		{name: "missing secret", body: `{"update_id":123}`, status: 403},
		{name: "incorrect secret", body: `{"update_id":123}`, headers: []string{"wrong"}, status: 403},
		{name: "multiple secrets", body: `{"update_id":123}`, headers: []string{"test-secret", "wrong"}, status: 403},
		{name: "missing update ID", body: `{"message":{}}`, headers: []string{"test-secret"}, status: 400},
		{name: "malformed update", body: `{"update_id":`, headers: []string{"test-secret"}, status: 400},
		{name: "oversize", body: strings.Repeat(" ", webhookBodyLimit+1), headers: []string{"test-secret"}, status: 413},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var update *models.Update
			handler := WebhookHandler("test-secret", func(_ context.Context, received *models.Update) { update = received })
			r := httptest.NewRequest(http.MethodPost, WebhookPath, strings.NewReader(tt.body))
			for _, value := range tt.headers {
				r.Header.Add(webhookSecretHeader, value)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tt.status {
				t.Fatalf("got %d, want %d", w.Code, tt.status)
			}
			if tt.status == http.StatusOK && (update == nil || update.ID != 123) {
				t.Fatal("expected the update to be dispatched")
			}
			if tt.status != http.StatusOK && update != nil {
				t.Fatal("invalid update was dispatched")
			}
		})
	}
}
