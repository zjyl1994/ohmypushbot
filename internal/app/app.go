package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/zjyl1994/ohmypushbot/internal/config"
	"github.com/zjyl1994/ohmypushbot/internal/httpapi"
	"github.com/zjyl1994/ohmypushbot/internal/limiter"
	"github.com/zjyl1994/ohmypushbot/internal/store"
	"github.com/zjyl1994/ohmypushbot/internal/telegram"
)

func Run(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	return run(ctx, cfg, log, net.Listen)
}

func run(ctx context.Context, cfg config.Config, log *slog.Logger, listen func(string, string) (net.Listener, error), botOptions ...bot.Option) error {
	tokens, err := store.Open(ctx, cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open SQLite: %w", err)
	}
	defer tokens.Close()

	var webhookSecret string
	if cfg.WebhookEnabled {
		webhookSecret, err = telegram.LoadWebhookSecret(cfg.DBPath)
		if err != nil {
			return fmt.Errorf("load webhook secret: %w", err)
		}
	}

	messageUpdates := bot.AllowedUpdates{"message"}
	options := []bot.Option{
		bot.WithSkipGetMe(),
		bot.WithNotAsyncHandlers(),
		bot.WithAllowedUpdates(messageUpdates),
		bot.WithErrorsHandler(func(err error) { log.Warn(safeTelegramError("process Telegram update", err).Error()) }),
	}
	tg, err := bot.New(cfg.Token, append(options, botOptions...)...)
	if err != nil {
		return safeTelegramError("initialize Telegram", err)
	}
	identityCtx, cancelIdentity := context.WithTimeout(ctx, 10*time.Second)
	me, err := tg.GetMe(identityCtx)
	cancelIdentity()
	if err != nil {
		return safeTelegramError("get Telegram bot identity", err)
	}
	if me == nil || strings.TrimSpace(me.Username) == "" {
		return errors.New("telegram returned an empty bot username")
	}

	username := strings.TrimSpace(me.Username)
	delivery := telegram.NewDelivery()
	command := telegram.CommandHandler(cfg.BaseURL, username, tokens, delivery, log)
	processUpdate := func(ctx context.Context, update *models.Update) error {
		err := command(ctx, tg, update)
		if err != nil {
			log.Warn("apply Telegram command failed", "error_type", fmt.Sprintf("%T", err))
		}
		return err
	}
	tg.RegisterHandlerMatchFunc(func(update *models.Update) bool {
		return update != nil && update.Message != nil
	}, func(ctx context.Context, _ *bot.Bot, update *models.Update) {
		_ = processUpdate(ctx, update)
	})
	sender := telegram.NewSender(func(sendCtx context.Context, job telegram.SendJob) error {
		err := delivery.SendMigratingPush(sendCtx, tg.SendMessage, job, tokens.RecordChatMigration)
		// A definitive refusal means the bot was kicked or blocked. Disable
		// the links for that chat so later pushes stop early with 410.
		if forbidden, ok := errors.AsType[*telegram.ForbiddenChatError](err); ok {
			disableCtx, cancel := context.WithTimeout(context.WithoutCancel(sendCtx), 5*time.Second)
			disabled, disableErr := tokens.DisableChatTokens(disableCtx, forbidden.ChatID)
			cancel()
			if disableErr != nil {
				log.Warn("disable push link failed", "error_type", fmt.Sprintf("%T", disableErr))
			} else if disabled > 0 {
				log.Warn("push link disabled after Telegram refused delivery", "links", disabled)
			}
		}
		return err
	}, delivery.ReadyAt, log)
	defer func() {
		flushTokenUsage(tokens, log, false)
		drainCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := sender.Close(drainCtx); err != nil {
			log.Warn("push queue drain interrupted", "error", err)
		}
		logPushStats(log, tokens.TokenLookupStats(), tokens.TokenUsageStats(), sender.Stats())
	}()

	var registered atomic.Bool
	router := newRouter(username, webhookSecret, tokens, sender, registered.Load, processUpdate, log)
	listener, err := listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	srv := &http.Server{
		Handler: router, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: time.Minute,
	}
	defer srv.Close()
	serverErr := make(chan error, 1)
	go func() { serverErr <- srv.Serve(listener) }()

	registerCtx, cancelRegistration := context.WithTimeout(ctx, 10*time.Second)
	defer cancelRegistration()
	if cfg.WebhookEnabled {
		ok, err := tg.SetWebhook(registerCtx, &bot.SetWebhookParams{
			URL:            cfg.BaseURL + telegram.WebhookPath,
			SecretToken:    webhookSecret,
			AllowedUpdates: messageUpdates,
		})
		if err != nil || !ok {
			return safeTelegramError("register Telegram webhook", err)
		}
	} else {
		ok, err := tg.DeleteWebhook(registerCtx, &bot.DeleteWebhookParams{})
		if err != nil || !ok {
			return safeTelegramError("clear Telegram webhook for polling", err)
		}
		pollCtx, cancel := context.WithCancel(ctx)
		pollDone := make(chan struct{})
		go func() {
			defer close(pollDone)
			tg.Start(pollCtx)
		}()
		defer func() {
			cancel()
			<-pollDone
		}()
	}

	cancelRegistration()
	registered.Store(true)
	log.Info("listening", "addr", listener.Addr(), "webhook", cfg.WebhookEnabled)
	statsTicker := time.NewTicker(time.Minute)
	defer statsTicker.Stop()
	usageTicker := time.NewTicker(30 * time.Second)
	defer usageTicker.Stop()
	for {
		select {
		case err := <-serverErr:
			if !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("serve HTTP: %w", err)
			}
			return nil
		case <-statsTicker.C:
			logPushStats(log, tokens.TokenLookupStats(), tokens.TokenUsageStats(), sender.Stats())
		case <-usageTicker.C:
			flushTokenUsage(tokens, log, true)
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			if err := srv.Shutdown(shutdownCtx); err != nil {
				return fmt.Errorf("shut down HTTP: %w", err)
			}
			return nil
		}
	}
}

func flushTokenUsage(tokens *store.Store, log *slog.Logger, retryTransient bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	started := time.Now()
	written, err := tokens.FlushTokenUsage(ctx, retryTransient)
	duration := time.Since(started)
	if err != nil {
		stats := tokens.TokenUsageStats()
		log.Warn("token usage flush failed", "written", written, "duration", duration,
			"failed_total", stats.Failed, "retried_total", stats.Retried)
	} else if written > 0 {
		log.Info("token usage flushed", "written", written, "duration", duration)
	}
}

func logPushStats(log *slog.Logger, tokens store.TokenLookupStats, usage store.TokenUsageStats, sender telegram.SenderStats) {
	log.Info("push service statistics", "token_cache_hits", tokens.CacheHits,
		"token_db_reads", tokens.SQLiteReads, "token_lookup_rejected", tokens.Rejected, "unknown_tokens", tokens.UnknownTokens,
		"token_usage_dropped", usage.Dropped, "token_usage_failed", usage.Failed, "token_usage_retried", usage.Retried,
		"accepted", sender.Accepted, "delivered", sender.Delivered, "failed", sender.Failed,
		"rejected", sender.Rejected, "rejected_chat_limit", sender.RejectedChatLimit,
		"rejected_queue_full", sender.RejectedQueueFull, "dropped", sender.Dropped, "expired", sender.Expired, "in_flight", sender.InFlight,
		"queued", sender.Queued, "oldest_queue_age", sender.OldestQueueAge)
}

func newRouter(username, webhookSecret string, tokens *store.Store, sender *telegram.Sender, acceptPush func() bool, processUpdate func(context.Context, *models.Update) error, log *slog.Logger) http.Handler {
	router := gin.New()
	_ = router.SetTrustedProxies(nil)
	metrics := newServiceMetrics(tokens, sender, acceptPush)
	router.Use(requestLog(log, metrics.observeRequest), recoverRequest(log))
	router.GET("/", httpapi.RootRedirectHandler(username))
	router.GET("/health", httpapi.HealthHandler())
	router.GET("/metrics", gin.WrapH(metrics))
	// The token travels in the path for links issued before the query and
	// header forms existed; keep both routes on one handler.
	pushHandler := httpapi.PushHandler(tokens, limiter.NewLRULimiter[store.PushToken](httpapi.PushLimiterCapacity), sender.Enqueue)
	pushGate := func(c *gin.Context) {
		if !acceptPush() {
			c.AbortWithStatus(http.StatusServiceUnavailable)
		}
	}
	router.POST("/push", pushGate, pushHandler)
	router.POST("/push/:token", pushGate, pushHandler)
	if webhookSecret != "" {
		router.POST(telegram.WebhookPath, gin.WrapH(telegram.WebhookHandler(webhookSecret, processUpdate)))
	}
	return router
}

// Telegram errors can contain API URLs or request data.
func safeTelegramError(action string, err error) error {
	var reason string
	switch {
	case errors.Is(err, bot.ErrorUnauthorized):
		reason = "unauthorized"
	case errors.Is(err, bot.ErrorBadRequest):
		reason = "request rejected"
	case errors.Is(err, bot.ErrorConflict):
		reason = "conflict"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		reason = "request canceled or timed out"
	default:
		reason = "Telegram API failure"
	}
	return fmt.Errorf("%s: %s", action, reason)
}
