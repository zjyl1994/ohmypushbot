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
	"sync/atomic"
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
				INSERT INTO push_tokens VALUES (43, X'08090A0B0C0D0E0F', 1760000000);
				INSERT INTO push_tokens VALUES (44, X'1011121314151617', 1760000000);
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

			// The Bearer and ?token= forms use their own fixture links so the
			// per-token rate limiter cannot mask one form with another.
			const pushPath = "/push/AAECAwQFBgc"
			const bearerToken = "CAkKCwwNDg8"
			const queryToken = "EBESExQVFhc"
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
			request := func(method, target, body string, header map[string]string) (int, error) {
				req, err := http.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
				if err != nil {
					return 0, err
				}
				for name, value := range header {
					req.Header.Set(name, value)
				}
				response, err := local.Do(req)
				if err != nil {
					return 0, err
				}
				response.Body.Close()
				return response.StatusCode, nil
			}
			sent := make(chan string, 3)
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
					if code, err := request(http.MethodGet, origin+"/health", "", nil); err != nil || code != http.StatusOK {
						return nil, fmt.Errorf("server not listening during registration: status=%d err=%v", code, err)
					}
					if code, err := request(http.MethodPost, origin+pushPath, "too early", nil); err != nil || code != http.StatusServiceUnavailable {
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
					var want string
					switch chatID {
					case "43":
						want = "bearer payload"
					case "44":
						want = "query payload"
					default:
						if tt.migrate {
							if !migrationSeen && chatID == "-42" {
								migrationSeen = true
								return reply(`{"ok":false,"error_code":400,"description":"group upgraded","parameters":{"migrate_to_chat_id":-1000000042}}`)
							}
							if !migrationSeen || chatID != "-1000000042" {
								return nil, errors.New("migrated push did not go to the new chat")
							}
						} else if chatID != "42" {
							return nil, errors.New("push went to the wrong chat: " + chatID)
						}
						want = "legacy payload"
					}
					if r.Form.Get("text") != want {
						return nil, fmt.Errorf("push to chat %s delivered %q, want %q", chatID, r.Form.Get("text"), want)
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
				if code, err := request(http.MethodGet, origin+"/health", "", nil); err == nil {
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
			beforePush := time.Now().Unix()
			if code, err := request(http.MethodPost, origin+pushPath, "legacy payload", nil); err != nil || code != http.StatusAccepted {
				t.Fatalf("old push link failed: status=%d err=%v", code, err)
			}
			bearerHeader := map[string]string{"Authorization": "Bearer " + bearerToken}
			if code, err := request(http.MethodPost, origin+"/push", "bearer payload", bearerHeader); err != nil || code != http.StatusAccepted {
				t.Fatalf("bearer push failed: status=%d err=%v", code, err)
			}
			if code, err := request(http.MethodPost, origin+"/push?token="+queryToken, "query payload", nil); err != nil || code != http.StatusAccepted {
				t.Fatalf("query push failed: status=%d err=%v", code, err)
			}
			delivered := make(map[string]bool, cap(sent))
			for range cap(sent) {
				select {
				case got := <-sent:
					delivered[got] = true
				case <-ctx.Done():
					t.Fatal("accepted pushes were not all delivered")
				}
			}
			for _, want := range []string{"legacy payload", "bearer payload", "query payload"} {
				if !delivered[want] {
					t.Fatalf("missing delivered text %q, got %v", want, delivered)
				}
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("shutdown failed: %v", err)
			}
			db, err := gorm.Open(sqlite.Open(path))
			if err != nil {
				t.Fatal(err)
			}
			usagePool, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			defer usagePool.Close()
			var persisted struct{ LastUsedAt int64 }
			if err := db.Raw("SELECT last_used_at FROM push_tokens WHERE token = X'0001020304050607'").Scan(&persisted).Error; err != nil {
				t.Fatal(err)
			}
			if persisted.LastUsedAt < beforePush || persisted.LastUsedAt > time.Now().Unix() {
				t.Fatalf("shutdown did not persist the accepted push time: %d", persisted.LastUsedAt)
			}
		})
	}
}

// pushRequest posts a push body and returns the status code.
func pushRequest(ctx context.Context, client *http.Client, target, body string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(body))
	if err != nil {
		return 0, err
	}
	response, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	response.Body.Close()
	return response.StatusCode, nil
}

func TestForbiddenPushDisablesLink(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	path := filepath.Join(t.TempDir(), "kicked.db")
	fixture, err := gorm.Open(sqlite.Open(path))
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.Exec(`
		CREATE TABLE push_tokens (chat_id INTEGER PRIMARY KEY AUTOINCREMENT, token BLOB, created_at INTEGER);
		CREATE UNIQUE INDEX idx_push_tokens_token ON push_tokens(token);
		INSERT INTO push_tokens VALUES (42, X'0001020304050607', 1760000000);
	`).Error; err != nil {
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
	refused := make(chan struct{}, 1)
	client := &http.Client{Transport: testTelegramTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"id":123,"username":"push_bot","first_name":"Push","is_bot":true}}`))}, nil
		case strings.HasSuffix(r.URL.Path, "/setWebhook"):
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`))}, nil
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			if err := r.ParseMultipartForm(1024); err != nil {
				return nil, err
			}
			select {
			case refused <- struct{}{}:
			default:
			}
			return &http.Response{StatusCode: http.StatusForbidden,
				Body: io.NopCloser(strings.NewReader(`{"ok":false,"error_code":403,"description":"Forbidden: bot was kicked"}`))}, nil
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
		t.Fatalf("startup failed: %v", err)
	case <-started:
	case <-ctx.Done():
		t.Fatal("startup did not finish")
	}

	if code, err := pushRequest(ctx, local, origin+pushPath, "kicked payload"); err != nil || code != http.StatusAccepted {
		t.Fatalf("push before the kick failed: status=%d err=%v", code, err)
	}
	select {
	case <-refused:
	case <-ctx.Done():
		t.Fatal("the kicked send was never attempted")
	}

	// The disable write races with this request by milliseconds. Poll until
	// the link reports 410; 429 is the per-second limiter and 202 means a
	// second refused delivery landed first.
	deadline := time.Now().Add(5 * time.Second)
	for {
		code, err := pushRequest(ctx, local, origin+pushPath, "after the kick")
		if err != nil {
			t.Fatalf("follow-up push failed: %v", err)
		}
		if code == http.StatusGone {
			break
		}
		if code != http.StatusTooManyRequests && code != http.StatusAccepted || time.Now().After(deadline) {
			t.Fatalf("follow-up push status=%d, want 410", code)
		}
		time.Sleep(200 * time.Millisecond)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("shutdown failed: %v", err)
	}
	db, err := gorm.Open(sqlite.Open(path))
	if err != nil {
		t.Fatal(err)
	}
	checkPool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer checkPool.Close()
	var disabled int64
	if err := db.Raw("SELECT COUNT(*) FROM push_tokens WHERE chat_id = 42 AND disabled_at IS NOT NULL").Scan(&disabled).Error; err != nil || disabled != 1 {
		t.Fatalf("disabled rows=%d err=%v", disabled, err)
	}
}

func TestPollingStartupServesPushes(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	path := filepath.Join(t.TempDir(), "polling.db")
	fixture, err := gorm.Open(sqlite.Open(path))
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.Exec(`
		CREATE TABLE push_tokens (chat_id INTEGER PRIMARY KEY AUTOINCREMENT, token BLOB, created_at INTEGER);
		CREATE UNIQUE INDEX idx_push_tokens_token ON push_tokens(token);
		INSERT INTO push_tokens VALUES (42, X'0001020304050607', 1760000000);
	`).Error; err != nil {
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
	cfg := config.Config{Token: "123:synthetic", Addr: "127.0.0.1:0", BaseURL: "https://push.example.com", DBPath: path, WebhookEnabled: false}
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
	var deleteSeen atomic.Bool
	sent := make(chan string, 1)
	client := &http.Client{Transport: testTelegramTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"id":123,"username":"push_bot","first_name":"Push","is_bot":true}}`))}, nil
		case strings.HasSuffix(r.URL.Path, "/deleteWebhook"):
			deleteSeen.Store(true)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":true}`))}, nil
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			// Hold the long poll until shutdown cancels it.
			<-r.Context().Done()
			return nil, r.Context().Err()
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			if err := r.ParseMultipartForm(1024); err != nil {
				return nil, err
			}
			if got := r.Form.Get("chat_id"); got != "42" {
				return nil, errors.New("push went to the wrong chat: " + got)
			}
			sent <- r.Form.Get("text")
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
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
		t.Fatalf("startup failed: %v", err)
	case <-started:
	case <-ctx.Done():
		t.Fatal("startup did not finish")
	}

	if !deleteSeen.Load() {
		t.Fatal("polling mode did not clear the Telegram webhook")
	}
	if code, err := pushRequest(ctx, local, origin+pushPath, "poll payload"); err != nil || code != http.StatusAccepted {
		t.Fatalf("polling push failed: status=%d err=%v", code, err)
	}
	select {
	case got := <-sent:
		if got != "poll payload" {
			t.Fatalf("unexpected delivered text: %q", got)
		}
	case <-ctx.Done():
		t.Fatal("accepted push was not delivered")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("shutdown failed: %v", err)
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
