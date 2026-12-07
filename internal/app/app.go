package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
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
	tg, err := bot.New(cfg.Token,
		bot.WithSkipGetMe(),
		bot.WithNotAsyncHandlers(),
		bot.WithAllowedUpdates(messageUpdates),
		bot.WithErrorsHandler(func(err error) { log.Warn(safeTelegramError("process Telegram update", err).Error()) }),
	)
	if err != nil {
		return safeTelegramError("initialize Telegram", err)
	}
	me, err := tg.GetMe(ctx)
	if err != nil {
		return safeTelegramError("get Telegram bot identity", err)
	}
	if me == nil || strings.TrimSpace(me.Username) == "" {
		return errors.New("Telegram returned an empty bot username")
	}

	username := strings.TrimSpace(me.Username)
	delivery := telegram.NewDelivery()
	tg.RegisterHandlerMatchFunc(func(update *models.Update) bool {
		return update != nil && update.Message != nil
	}, telegram.CommandHandler(cfg.BaseURL, username, tokens, delivery, log))
	sender := telegram.NewSender(func(sendCtx context.Context, job telegram.SendJob) error {
		return delivery.SendPush(sendCtx, tg.SendMessage, job)
	}, log)
	defer func() {
		drainCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := sender.Close(drainCtx); err != nil {
			log.Warn("push queue drain interrupted", "error", err)
		}
	}()

	router := gin.New()
	_ = router.SetTrustedProxies(nil)
	router.Use(requestLog(log), recoverRequest(log))
	router.GET("/", httpapi.RootRedirectHandler(username))
	router.GET("/health", httpapi.HealthHandler())
	router.POST("/push/:token", httpapi.PushHandler(tokens, limiter.NewLRULimiter[store.PushToken](10000), sender.Enqueue))
	if cfg.WebhookEnabled {
		router.POST(telegram.WebhookPath, gin.WrapH(telegram.WebhookHandler(webhookSecret, tg.ProcessUpdate)))
	}

	listener, err := net.Listen("tcp", cfg.Addr)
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

	if cfg.WebhookEnabled {
		ok, err := tg.SetWebhook(ctx, &bot.SetWebhookParams{
			URL:            cfg.BaseURL + telegram.WebhookPath,
			SecretToken:    webhookSecret,
			AllowedUpdates: messageUpdates,
		})
		if err != nil || !ok {
			return safeTelegramError("register Telegram webhook", err)
		}
	} else {
		ok, err := tg.DeleteWebhook(ctx, &bot.DeleteWebhookParams{})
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

	log.Info("listening", "addr", listener.Addr(), "webhook", cfg.WebhookEnabled)
	select {
	case err := <-serverErr:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve HTTP: %w", err)
		}
		return nil
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shut down HTTP: %w", err)
		}
		return nil
	}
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
