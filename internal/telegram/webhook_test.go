package telegram

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

func TestLoadWebhookSecretConcurrentCreation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bot.db")
	type result struct {
		secret string
		err    error
	}

	results := make(chan result, 12)
	start := make(chan struct{})
	var callers sync.WaitGroup
	for range cap(results) {
		callers.Go(func() {
			<-start
			secret, err := LoadWebhookSecret(path + "?_pragma=busy_timeout(5000)")
			results <- result{secret, err}
		})
	}
	close(start)
	callers.Wait()
	close(results)

	var want string
	for got := range results {
		if got.err != nil || got.secret == "" {
			t.Fatalf("could not load secret: %v", got.err)
		}
		if want == "" {
			want = got.secret
		}
		if got.secret != want {
			t.Fatal("concurrent startup observed different secrets")
		}
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Name() != "bot.db.webhook-secret" {
		t.Fatalf("unexpected generated files: %v", files)
	}
}

func TestLoadWebhookSecretRejectsInvalidExistingState(t *testing.T) {
	for _, tt := range []struct {
		name, value string
		mode        os.FileMode
	}{
		{name: "malformed", value: "invalid", mode: 0o600},
		{name: "too broadly readable", value: strings.Repeat("A", 43), mode: 0o644},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "bot.db")
			file := path + ".webhook-secret"
			if err := os.WriteFile(file, []byte(tt.value), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(file, tt.mode); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadWebhookSecret(path); err == nil {
				t.Fatal("invalid secret was accepted")
			}
			unchanged, err := os.ReadFile(file)
			if err != nil || string(unchanged) != tt.value {
				t.Fatalf("invalid secret was altered: %v", err)
			}
		})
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
			handler := WebhookHandler("test-secret", func(_ context.Context, received *models.Update) error { update = received; return nil })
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

func TestWebhookReturnsRetryableStatusOnCommandWriteFailure(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, WebhookPath, strings.NewReader(`{"update_id":123}`))
	r.Header.Set(webhookSecretHeader, "test-secret")
	w := httptest.NewRecorder()
	WebhookHandler("test-secret", func(context.Context, *models.Update) error {
		return errors.New("write failed")
	})(w, r)
	if w.Code != http.StatusServiceUnavailable || w.Body.Len() != 0 {
		t.Fatalf("got %d %q, want an empty 503", w.Code, w.Body)
	}
}
