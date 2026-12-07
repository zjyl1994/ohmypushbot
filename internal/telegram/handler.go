package telegram

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/zjyl1994/ohmypushbot/internal/store"
)

func CommandHandler(baseURL, username string, s *store.Store, delivery *Delivery, log *slog.Logger) bot.HandlerFunc {
	return func(ctx context.Context, b *bot.Bot, update *models.Update) {
		if update == nil || update.Message == nil {
			return
		}

		msg := update.Message
		cmd := parseCommand(msg.Text, username)
		if cmd == "" {
			return
		}

		switch cmd {
		case "/start":
			handleStart(ctx, b, msg, baseURL, s, delivery, log)
		case "/revoke":
			handleRevoke(ctx, b, msg, baseURL, s, delivery, log)
		case "/ping":
			handlePing(ctx, b, msg, delivery, log)
		}
	}
}

func parseCommand(text, username string) string {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return ""
	}
	cmd, target, addressed := strings.Cut(fields[0], "@")
	if addressed && !strings.EqualFold(target, username) {
		return ""
	}
	return cmd
}

func handleStart(ctx context.Context, b *bot.Bot, msg *models.Message, baseURL string, s *store.Store, delivery *Delivery, log *slog.Logger) {
	token, err := s.GetOrCreateToken(ctx, msg.Chat.ID)
	if err != nil {
		log.Error("issue token failed", "error_type", fmt.Sprintf("%T", err))
		return
	}
	link := fmt.Sprintf("%s/push/%s", baseURL, token)
	reply := "Push URL:\n" + link + "\n\nQuery params:\n- silent: send silently\n- mark: Markdown message\n\nUse /revoke to disable this link."
	if err := delivery.Send(ctx, b.SendMessage, msg.Chat.ID, bot.SendMessageParams{
		Text: reply,
	}); err != nil {
		log.Warn("send start reply failed", "reason", SendErrorReason(err))
	}
}

func handleRevoke(ctx context.Context, b *bot.Bot, msg *models.Message, baseURL string, s *store.Store, delivery *Delivery, log *slog.Logger) {
	token, err := s.RotateToken(ctx, msg.Chat.ID)
	if err != nil {
		log.Error("issue token failed", "error_type", fmt.Sprintf("%T", err))
		return
	}
	link := fmt.Sprintf("%s/push/%s", baseURL, token)
	reply := "Old link revoked. New URL:\n" + link + "\n\nQuery params:\n- silent: send silently\n- mark: Markdown message"
	if err := delivery.Send(ctx, b.SendMessage, msg.Chat.ID, bot.SendMessageParams{
		Text: reply,
	}); err != nil {
		log.Warn("send revoke reply failed", "reason", SendErrorReason(err))
	}
}

func handlePing(ctx context.Context, b *bot.Bot, msg *models.Message, delivery *Delivery, log *slog.Logger) {
	if err := delivery.Send(ctx, b.SendMessage, msg.Chat.ID, bot.SendMessageParams{
		Text: "Pong!",
		ReplyParameters: &models.ReplyParameters{
			MessageID: msg.ID,
			ChatID:    msg.Chat.ID,
		},
	}); err != nil {
		log.Warn("send ping reply failed", "reason", SendErrorReason(err))
	}
}
