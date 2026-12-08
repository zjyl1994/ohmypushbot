package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/zjyl1994/ohmypushbot/internal/store"
	"github.com/zjyl1994/ohmypushbot/internal/telegram"
	"github.com/zjyl1994/ohmypushbot/internal/version"
)

func TestMetricsReportsServiceStats(t *testing.T) {
	gin.SetMode(gin.TestMode)
	tokens, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "metrics.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tokens.Close()
	token, err := tokens.GetOrCreateToken(t.Context(), 42)
	if err != nil {
		t.Fatal(err)
	}
	other, err := tokens.GetOrCreateToken(t.Context(), 43)
	if err != nil {
		t.Fatal(err)
	}
	previousRevision := version.Revision
	version.Revision = "test-revision"
	defer func() { version.Revision = previousRevision }()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	sender := telegram.NewSender(func(context.Context, telegram.SendJob) error { return nil },
		func(int64) time.Time { return time.Time{} }, log)
	defer sender.Close(t.Context())

	ready := false
	router := newRouter("push_bot", "", tokens, sender, func() bool { return ready }, nil, log)
	request := func(method, path, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(method, path, strings.NewReader(body)))
		if response.Code != want {
			t.Fatalf("%s %s returned %d, want %d", method, path, response.Code, want)
		}
		return response
	}
	type routeStats struct {
		Requests uint64            `json:"requests_total"`
		Statuses map[string]uint64 `json:"status_total"`
		Duration float64           `json:"duration_seconds_total"`
	}
	type snapshot struct {
		Ready       int                   `json:"ready"`
		Uptime      float64               `json:"uptime_seconds"`
		Build       map[string]string     `json:"build"`
		Push        map[string]float64    `json:"push"`
		TokenLookup map[string]uint64     `json:"token_lookup"`
		TokenUsage  map[string]uint64     `json:"token_usage"`
		HTTP        map[string]routeStats `json:"http"`
	}
	scrape := func() snapshot {
		t.Helper()
		response := request(http.MethodGet, "/metrics", "", http.StatusOK)
		if response.Header().Get("Content-Type") != "application/json; charset=utf-8" ||
			response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected response headers: %v", response.Header())
		}
		for _, value := range []string{token.String(), other.String(), "private-payload", "private-query", "private-path", "cmdline", "memstats"} {
			if strings.Contains(response.Body.String(), value) {
				t.Fatalf("metrics exposed %q", value)
			}
		}
		var result snapshot
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if got := scrape(); got.Ready != 0 || got.Push["accepted_total"] != 0 || got.Build["revision"] != "test-revision" {
		t.Fatalf("unexpected startup stats: %+v", got)
	}
	path := "/push/" + token.String() + "?extra=private-query"
	request(http.MethodPost, path, "private-payload", http.StatusServiceUnavailable)
	ready = true
	request(http.MethodPost, path, "private-payload", http.StatusAccepted)
	queryForm := httptest.NewRecorder()
	router.ServeHTTP(queryForm, httptest.NewRequest(http.MethodPost, "/push?token="+other.String(), strings.NewReader("private-payload")))
	if queryForm.Code != http.StatusAccepted {
		t.Fatalf("query push returned %d, want %d", queryForm.Code, http.StatusAccepted)
	}
	request(http.MethodGet, "/private-path", "", http.StatusNotFound)
	request(http.MethodGet, "/debug/vars", "", http.StatusNotFound)
	if err := sender.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := scrape()
	if got.Ready != 1 || got.Uptime < 0 || got.Push["accepted_total"] != 2 || got.Push["delivered_total"] != 2 ||
		got.TokenLookup["sqlite_reads_total"] != 2 || got.Build["revision"] != "test-revision" || len(got.TokenUsage) == 0 {
		t.Fatalf("unexpected service stats: %+v", got)
	}
	push := got.HTTP["/push/:token"]
	if push.Requests != 2 || push.Statuses["202"] != 1 || push.Statuses["503"] != 1 || push.Duration <= 0 ||
		got.HTTP["unmatched"].Statuses["404"] != 2 || got.HTTP["/metrics"].Requests != 0 {
		t.Fatalf("unexpected HTTP stats: %+v", got.HTTP)
	}
	query := got.HTTP["/push"]
	if query.Requests != 1 || query.Statuses["202"] != 1 || query.Duration <= 0 {
		t.Fatalf("unexpected query-form stats: %+v", query)
	}
}
