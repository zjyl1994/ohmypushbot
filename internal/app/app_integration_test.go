//go:build integration

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/go-telegram/bot"
	"gorm.io/gorm"

	"github.com/zjyl1994/ohmypushbot/internal/config"
)

type testTelegramTransport func(*http.Request) (*http.Response, error)

func (f testTelegramTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestWebhookStartupAndPushWithProductionToken(t *testing.T) {
	for _, tt := range []struct {
		name    string
		reject  bool
		migrate bool
	}{
		{name: "successful startup delivers a legacy push"},
		{name: "migrated group accepts the old link", migrate: true},
		{name: "registration failure closes the listener", reject: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			path := filepath.Join(t.TempDir(), "production.db")
			fixture, err := gorm.Open(sqlite.Open(path))
			if err != nil {
				t.Fatal(err)
			}
			var legacyChatID int64 = 42
			if tt.migrate {
				legacyChatID = -42
			}
			if err := fixture.Exec(`
				CREATE TABLE push_tokens (chat_id INTEGER PRIMARY KEY AUTOINCREMENT, token BLOB, created_at INTEGER);
				CREATE UNIQUE INDEX idx_push_tokens_token ON push_tokens(token);
				INSERT INTO push_tokens VALUES (?, X'0001020304050607', 1760000000);
			`, legacyChatID).Error; err != nil {
				t.Fatal(err)
			}
			pool, err := fixture.DB()
			if err != nil {
				t.Fatal(err)
			}
			if err := pool.Close(); err != nil {
				t.Fatal(err)
			}

			const pushPath = "/push/AAECAwQFBgc"
			cfg := config.Config{Token: "123:synthetic", Addr: "127.0.0.1:0", BaseURL: "https://push.example.com", DBPath: path, WebhookEnabled: true}
			local := &http.Client{Transport: &http.Transport{}, Timeout: time.Second}
			defer local.CloseIdleConnections()
			var origin string
			listen := func(network, address string) (net.Listener, error) {
				listener, err := net.Listen(network, address)
				if err == nil {
					origin = "http://" + listener.Addr().String()
				}
				return listener, err
			}
			request := func(method, target, body string) (int, error) {
				req, err := http.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
				if err != nil {
					return 0, err
				}
				response, err := local.Do(req)
				if err != nil {
					return 0, err
				}
				response.Body.Close()
				return response.StatusCode, nil
			}
			sent := make(chan string, 1)
			migrationSeen := false
			client := &http.Client{Transport: testTelegramTransport(func(r *http.Request) (*http.Response, error) {
				reply := func(body string) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
				}
				switch {
				case strings.HasSuffix(r.URL.Path, "/getMe"):
					return reply(`{"ok":true,"result":{"id":123,"username":"push_bot","first_name":"Push","is_bot":true}}`)
				case strings.HasSuffix(r.URL.Path, "/setWebhook"):
					if err := r.ParseMultipartForm(1024); err != nil {
						return nil, err
					}
					if r.Form.Get("url") != cfg.BaseURL+"/webhook" || len(r.Form.Get("secret_token")) != 43 ||
						r.Form.Get("allowed_updates") != `["message"]` || r.Form.Get("drop_pending_updates") == "true" {
						return nil, errors.New("unexpected registration settings")
					}
					if code, err := request(http.MethodGet, origin+"/health", ""); err != nil || code != http.StatusOK {
						return nil, fmt.Errorf("server not listening during registration: status=%d err=%v", code, err)
					}
					if code, err := request(http.MethodPost, origin+pushPath, "too early"); err != nil || code != http.StatusServiceUnavailable {
						return nil, fmt.Errorf("push accepted before registration: status=%d err=%v", code, err)
					}
					if tt.reject {
						return reply(`{"ok":false,"error_code":400,"description":"Bad Request"}`)
					}
					return reply(`{"ok":true,"result":true}`)
				case strings.HasSuffix(r.URL.Path, "/sendMessage"):
					if err := r.ParseMultipartForm(1024); err != nil {
						return nil, err
					}
					chatID := r.Form.Get("chat_id")
					if tt.migrate {
						if !migrationSeen && chatID == "-42" {
							migrationSeen = true
							return reply(`{"ok":false,"error_code":400,"description":"group upgraded","parameters":{"migrate_to_chat_id":-1000000042}}`)
						}
						if !migrationSeen || chatID != "-1000000042" {
							return nil, errors.New("migrated push did not go to the new chat")
						}
					} else if chatID != "42" {
						return nil, errors.New("push went to the wrong chat")
					}
					sent <- r.Form.Get("text")
					return reply(`{"ok":true,"result":{"message_id":1}}`)
				default:
					return nil, errors.New("unexpected Telegram API method")
				}
			})}

			started := make(chan struct{}, 1)
			log := slog.New(startLogger{Handler: slog.NewTextHandler(io.Discard, nil), started: started})
			done := make(chan error, 1)
			go func() { done <- run(ctx, cfg, log, listen, bot.WithHTTPClient(time.Minute, client)) }()
			select {
			case err := <-done:
				if !tt.reject || err == nil || err.Error() != "register Telegram webhook: request rejected" {
					t.Fatalf("unexpected startup failure: %v", err)
				}
				if code, err := request(http.MethodGet, origin+"/health", ""); err == nil {
					t.Fatalf("listener still serves after failure: status=%d", code)
				}
				return
			case <-started:
				if tt.reject {
					t.Fatal("registration failure was treated as success")
				}
			case <-ctx.Done():
				t.Fatal("startup did not finish")
			}
			if code, err := request(http.MethodPost, origin+pushPath, "legacy payload"); err != nil || code != http.StatusAccepted {
				t.Fatalf("old push link failed: status=%d err=%v", code, err)
			}
			select {
			case got := <-sent:
				if got != "legacy payload" {
					t.Fatalf("unexpected delivered text: %q", got)
				}
			case <-ctx.Done():
				t.Fatal("accepted push was not delivered")
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("shutdown failed: %v", err)
			}
		})
	}
}

type startLogger struct {
	slog.Handler
	started chan<- struct{}
}

func (l startLogger) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "listening" {
		l.started <- struct{}{}
	}
	return l.Handler.Handle(ctx, record)
}
