package app

import (
	"expvar"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/zjyl1994/ohmypushbot/internal/store"
	"github.com/zjyl1994/ohmypushbot/internal/telegram"
	"github.com/zjyl1994/ohmypushbot/internal/version"
)

type serviceMetrics struct {
	vars   expvar.Map
	routes map[string]*routeMetrics
}

type routeMetrics struct {
	requests expvar.Int
	statuses expvar.Map
	duration expvar.Float
}

func newServiceMetrics(tokens *store.Store, sender *telegram.Sender, ready func() bool) *serviceMetrics {
	started := time.Now()
	m := &serviceMetrics{routes: make(map[string]*routeMetrics)}
	m.vars.Init()
	m.vars.Set("ready", expvar.Func(func() any {
		if ready() {
			return 1
		}
		return 0
	}))
	m.vars.Set("uptime_seconds", expvar.Func(func() any { return time.Since(started).Seconds() }))
	m.vars.Set("build", expvar.Func(func() any {
		return map[string]string{"revision": version.Revision}
	}))
	m.vars.Set("push", expvar.Func(func() any {
		s := sender.Stats()
		return map[string]any{
			"accepted_total": s.Accepted, "delivered_total": s.Delivered, "failed_total": s.Failed,
			"expired_total": s.Expired, "dropped_total": s.Dropped, "rejected_total": s.Rejected,
			"rejected_chat_limit_total": s.RejectedChatLimit, "rejected_queue_full_total": s.RejectedQueueFull,
			"queued": s.Queued, "in_flight": s.InFlight, "oldest_queue_age_seconds": s.OldestQueueAge.Seconds(),
		}
	}))
	m.vars.Set("token_lookup", expvar.Func(func() any {
		s := tokens.TokenLookupStats()
		return map[string]uint64{
			"cache_hits_total": s.CacheHits, "sqlite_reads_total": s.SQLiteReads,
			"unknown_tokens_total": s.UnknownTokens, "rejected_total": s.Rejected,
		}
	}))
	m.vars.Set("token_usage", expvar.Func(func() any {
		s := tokens.TokenUsageStats()
		return map[string]uint64{"dropped_total": s.Dropped, "failed_total": s.Failed, "retried_total": s.Retried}
	}))
	httpVars := new(expvar.Map).Init()
	for _, route := range []string{"/", "/health", "/push", "/push/:token", telegram.WebhookPath, "unmatched"} {
		stats := &routeMetrics{}
		stats.statuses.Init()
		routeVars := new(expvar.Map).Init()
		routeVars.Set("requests_total", &stats.requests)
		routeVars.Set("status_total", &stats.statuses)
		routeVars.Set("duration_seconds_total", &stats.duration)
		httpVars.Set(route, routeVars)
		m.routes[route] = stats
	}
	m.vars.Set("http", httpVars)
	return m
}

func (m *serviceMetrics) observeRequest(route string, status int, duration time.Duration) {
	if route == "/metrics" {
		return
	}
	stats := m.routes[route]
	if stats == nil {
		stats = m.routes["unmatched"]
	}
	stats.requests.Add(1)
	stats.statuses.Add(strconv.Itoa(status), 1)
	stats.duration.Add(duration.Seconds())
}

func (m *serviceMetrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = fmt.Fprintln(w, m.vars.String())
}
