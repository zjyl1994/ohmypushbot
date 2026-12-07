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
		return errors.New("Telegram returned an empty bot username")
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
		return delivery.SendMigratingPush(sendCtx, tg.SendMessage, job, tokens.RecordChatMigration)
	}, delivery.ReadyAt, log)
	defer func() {
		drainCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := sender.Close(drainCtx); err != nil {
			log.Warn("push queue drain interrupted", "error", err)
		}
		logPushStats(log, tokens.TokenLookupStats(), sender.Stats())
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
	for {
		select {
		case err := <-serverErr:
			if !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("serve HTTP: %w", err)
			}
			return nil
		case <-statsTicker.C:
			logPushStats(log, tokens.TokenLookupStats(), sender.Stats())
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

func logPushStats(log *slog.Logger, tokens store.TokenLookupStats, sender telegram.SenderStats) {
	log.Info("push service statistics", "token_cache_hits", tokens.CacheHits,
		"token_db_reads", tokens.SQLiteReads, "unknown_tokens", tokens.UnknownTokens,
		"accepted", sender.Accepted, "delivered", sender.Delivered, "failed", sender.Failed,
		"rejected", sender.Rejected, "dropped", sender.Dropped, "in_flight", sender.InFlight,
		"queued", sender.Queued, "oldest_queue_age", sender.OldestQueueAge)
}

func newRouter(username, webhookSecret string, tokens *store.Store, sender *telegram.Sender, acceptPush func() bool, processUpdate func(context.Context, *models.Update) error, log *slog.Logger) http.Handler {
	router := gin.New()
	_ = router.SetTrustedProxies(nil)
	router.Use(requestLog(log), recoverRequest(log))
	router.GET("/", httpapi.RootRedirectHandler(username))
	router.GET("/health", httpapi.HealthHandler())
	router.POST("/push/:token", func(c *gin.Context) {
		if !acceptPush() {
			c.AbortWithStatus(http.StatusServiceUnavailable)
		}
	}, httpapi.PushHandler(tokens, limiter.NewLRULimiter[store.PushToken](10000), sender.Enqueue))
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
