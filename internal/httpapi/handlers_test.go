package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-telegram/bot/models"

	"github.com/zjyl1994/ohmypushbot/internal/limiter"
	"github.com/zjyl1994/ohmypushbot/internal/store"
	"github.com/zjyl1994/ohmypushbot/internal/telegram"
)

func TestPushProductionContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tokens, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "push.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tokens.Close()
	token, err := tokens.GetOrCreateToken(t.Context(), 42)
	if err != nil {
		t.Fatal(err)
	}

	const mixedMarkdown = "# 发布\n\n1. **检查**\n   - [x] 记录\n\n> 完成\n\n| Name | Status |\n| --- | --- |\n| A | OK |"
	const prettyJSON = "{\n  \"event\": \"发布\",\n  \"ok\": true\n}"
	const jsonCode = "```json\n" + prettyJSON + "\n```"
	const jsonBody = `{"event":"发布","ok":true}`
	const mixedTelegram = "*发布*\n\n1\\. *检查*\n  • ☑ 记录\n\n> 完成\n\n```\nName | Status\n-------------\nA    | OK\n```"

	unknown := token
	unknown[0] ^= 1
	for _, tt := range []struct {
		name, path, body string
		authorization    string
		contentType      string
		status           int
		response         string
		text, plainText  string
		mark, silent     bool
		queueFull        bool
		brokenBody       bool
	}{
		{name: "plain", body: " hello ", status: 202, text: "hello"},
		{name: "token in query string", path: "/push?token=" + token.String(), body: "hello", status: 202, text: "hello"},
		{name: "token in bearer header", path: "/push", authorization: "Bearer " + token.String(), body: "hello", status: 202, text: "hello"},
		{name: "bearer scheme is case-insensitive", path: "/push", authorization: "bEaReR  " + token.String(), body: "hello", status: 202, text: "hello"},
		{name: "missing token", path: "/push", body: "hello", status: 400, response: "missing push token"},
		{name: "bearer header without credential", path: "/push", authorization: "Bearer", body: "hello", status: 400, response: "missing push token"},
		{name: "non-bearer authorization scheme", path: "/push", authorization: "Basic dXNlcjpwYXNz", body: "hello", status: 400, response: "missing push token"},
		{name: "invalid bearer credential", path: "/push", authorization: "Bearer nope", body: "hello", status: 400, response: "invalid token format"},
		{name: "invalid UTF-8 JSON falls back to text", contentType: "application/json", body: "{\"a\":\"\xff\"}", status: 202, text: "{\"a\":\"\xff\"}"},
		{name: "path token wins over query", path: "/push/" + token.String() + "?token=" + unknown.String(), body: "hello", status: 202, text: "hello"},
		{name: "JSON body formats without mark", contentType: "Application/JSON; charset=utf-8", body: jsonBody, status: 202, text: jsonCode, plainText: prettyJSON, mark: true},
		{name: "vendor JSON uses JSON formatting with mark and silent", contentType: "application/problem+json", path: "?mark&silent", body: jsonBody, status: 202, text: jsonCode, plainText: prettyJSON, mark: true, silent: true},
		{name: "invalid JSON falls back to original text", contentType: "application/json", body: `{"a":`, status: 202, text: `{"a":`},
		{name: "JSON-looking plain text is unchanged", contentType: "text/plain", body: jsonBody, status: 202, text: jsonBody},
		{name: "oversize JSON keeps the legacy byte cutoff", contentType: "application/json", body: jsonBody + strings.Repeat(" ", 65536) + "ignored", status: 202, text: jsonBody},
		{name: "presence flags", path: "?mark=false&silent=0", body: "# Title", status: 202, text: "*Title*", plainText: "# Title", mark: true, silent: true},
		{name: "list keeps structure and fallback source", path: "?mark", body: "- first\n- second", status: 202, text: "• first\n• second", plainText: "- first\n- second", mark: true},
		{name: "mixed markdown keeps structure and silent", path: "?mark&silent", body: mixedMarkdown, status: 202, text: mixedTelegram, plainText: mixedMarkdown, mark: true, silent: true},
		{name: "mixed markdown without mark stays literal", path: "?silent", body: mixedMarkdown, status: 202, text: mixedMarkdown, silent: true},
		{name: "ignore bytes past 64 KiB", body: "hello" + strings.Repeat(" ", 65531) + "ignored", status: 202, text: "hello"},
		{name: "invalid UTF-8 stays accepted", body: "a\xffb", status: 202, text: "a\xffb"},
		{name: "unicode message at the limit", body: strings.Repeat("中", 3000), status: 202, text: strings.Repeat("中", 3000)},
		{name: "long unicode message keeps rune boundaries", body: strings.Repeat("中", 3001), status: 202, text: strings.Repeat("中", 2985) + "... (truncated)"},
		{name: "body read failure", brokenBody: true, status: 400, response: "read body failed"},
		{name: "queue backpressure", body: "hello", queueFull: true, status: 503, response: "message queue full"},
		{name: "empty", body: " ", status: 400, response: "empty body"},
		{name: "invalid token", path: "/push/invalid!", body: "hello", status: 400, response: "invalid token format"},
		{name: "unknown token", path: "/push/" + unknown.String(), body: "hello", status: 401, response: "invalid token"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			router := gin.New()
			var jobs []telegram.SendJob
			push := PushHandler(tokens, limiter.NewLRULimiter[store.PushToken](10), func(job telegram.SendJob) bool {
				if tt.queueFull {
					return false
				}
				jobs = append(jobs, job)
				return true
			})
			router.POST("/push", push)
			router.POST("/push/:token", push)
			path := tt.path
			if !strings.HasPrefix(path, "/") {
				path = "/push/" + token.String() + path
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(tt.body))
			if tt.authorization != "" {
				r.Header.Set("Authorization", tt.authorization)
			}
			if tt.contentType != "" {
				r.Header.Set("Content-Type", tt.contentType)
			}
			if tt.brokenBody {
				r.Body = brokenRequestBody{}
			}
			router.ServeHTTP(w, r)
			if w.Code != tt.status || w.Body.String() != tt.response {
				t.Fatalf("got %d %q, want %d %q", w.Code, w.Body, tt.status, tt.response)
			}
			if tt.status != http.StatusAccepted {
				if len(jobs) != 0 {
					t.Fatal("request unexpectedly enqueued")
				}
				return
			}
			if len(jobs) != 1 {
				t.Fatalf("got %d jobs, want one", len(jobs))
			}
			job := jobs[0]
			var mode models.ParseMode
			if tt.mark {
				mode = models.ParseModeMarkdown
			}
			if job.ChatID != 42 || job.Text != tt.text || job.PlainText != tt.plainText || job.ParseMode != mode || job.DisableNotification != tt.silent {
				t.Fatalf("unexpected job: %+v", job)
			}
		})
	}
}

type brokenRequestBody struct{}

func (brokenRequestBody) Read([]byte) (int, error) { return 0, errors.New("interrupted read") }
func (brokenRequestBody) Close() error             { return nil }

func TestPushSecondRequestReturnsRateLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tokens, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "rate.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tokens.Close()
	token, err := tokens.GetOrCreateToken(t.Context(), 42)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		enqueued := 0
		router := gin.New()
		router.POST("/push/:token", PushHandler(tokens, limiter.NewLRULimiter[store.PushToken](1), func(telegram.SendJob) bool {
			enqueued++
			return true
		}))
		path := "/push/" + token.String()
		silent := httptest.NewRecorder()
		router.ServeHTTP(silent, httptest.NewRequest(http.MethodPost, path+"?silent", strings.NewReader("silent")))
		first := httptest.NewRecorder()
		router.ServeHTTP(first, httptest.NewRequest(http.MethodPost, path, strings.NewReader("first")))
		unknown := token
		unknown[0] ^= 1
		for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests} {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/push/"+unknown.String(), strings.NewReader("unknown")))
			if w.Code != status {
				t.Fatalf("unknown token returned %d, want %d", w.Code, status)
			}
		}
		second := httptest.NewRecorder()
		router.ServeHTTP(second, httptest.NewRequest(http.MethodPost, path, strings.NewReader("second")))
		if silent.Code != http.StatusAccepted || first.Code != http.StatusAccepted || second.Code != http.StatusTooManyRequests ||
			second.Body.String() != "rate limit exceeded" || enqueued != 2 {
			t.Fatalf("unexpected responses: silent=%d ordinary=%d second=%d (%s), enqueued=%d", silent.Code, first.Code, second.Code, second.Body, enqueued)
		}
	})
}

func TestPushDisabledTokenIsRejected(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := t.Context()
	tokens, err := store.Open(ctx, filepath.Join(t.TempDir(), "disabled.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tokens.Close()
	token, err := tokens.GetOrCreateToken(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}
	if disabled, err := tokens.DisableChatTokens(ctx, 42); err != nil || disabled != 1 {
		t.Fatalf("disable: rows=%d err=%v", disabled, err)
	}

	synctest.Test(t, func(t *testing.T) {
		var enqueued int
		router := gin.New()
		push := PushHandler(tokens, limiter.NewLRULimiter[store.PushToken](10), func(telegram.SendJob) bool {
			enqueued++
			return true
		})
		router.POST("/push", push)
		router.POST("/push/:token", push)

		const gone = "push link disabled; the recipient must send /start to the bot to restore it"
		for _, tt := range []struct {
			name          string
			target        string
			authorization string
		}{
			{name: "path form", target: "/push/" + token.String()},
			{name: "query form", target: "/push?token=" + token.String()},
			{name: "bearer form", target: "/push", authorization: "Bearer " + token.String()},
		} {
			if tt.name != "path form" {
				// Free the per-second budget consumed by the previous form.
				time.Sleep(time.Second)
			}
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, tt.target, strings.NewReader("hello"))
			if tt.authorization != "" {
				r.Header.Set("Authorization", tt.authorization)
			}
			router.ServeHTTP(w, r)
			if w.Code != http.StatusGone || w.Body.String() != gone {
				t.Fatalf("%s: got %d %q, want 410", tt.name, w.Code, w.Body)
			}
		}

		// A disabled token still shares the per-second rate budget, so a
		// repeated push in the same second is throttled.
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/push/"+token.String(), strings.NewReader("again")))
		if w.Code != http.StatusTooManyRequests || w.Body.String() != "rate limit exceeded" {
			t.Fatalf("repeated disabled push: got %d %q, want 429", w.Code, w.Body)
		}

		unknown := token
		unknown[0] ^= 1
		w = httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/push/"+unknown.String(), strings.NewReader("unknown")))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("unknown token got %d, want 401", w.Code)
		}
		if enqueued != 0 {
			t.Fatalf("disabled pushes enqueued %d jobs", enqueued)
		}
	})
}

func TestPushTokenValidationFailureReturnsBadGateway(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tokens, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "canceled.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tokens.Close()
	token, err := tokens.GetOrCreateToken(t.Context(), 42)
	if err != nil {
		t.Fatal(err)
	}

	router := gin.New()
	router.POST("/push/:token", PushHandler(tokens, limiter.NewLRULimiter[store.PushToken](10), func(telegram.SendJob) bool { return true }))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/push/"+token.String(), strings.NewReader("hello")).WithContext(ctx)
	router.ServeHTTP(w, r)
	if w.Code != http.StatusBadGateway || w.Body.String() != "token validation failed" {
		t.Fatalf("canceled lookup returned %d %q, want 502", w.Code, w.Body)
	}
}

func TestHealthProductionFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/health", HealthHandler())
	router.GET("/", RootRedirectHandler("example_bot"))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	var body map[string]json.RawMessage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil ||
		len(body) != 2 || body["server_time"] == nil || body["timestamp"] == nil {
		t.Fatalf("unexpected health response: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusFound || w.Header().Get("Location") != "https://t.me/example_bot" {
		t.Fatalf("unexpected root redirect: %d %q", w.Code, w.Header().Get("Location"))
	}
}
