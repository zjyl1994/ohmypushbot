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

func CommandHandler(baseURL, username string, s *store.Store, delivery *Delivery, log *slog.Logger) func(context.Context, *bot.Bot, *models.Update) error {
	return func(ctx context.Context, b *bot.Bot, update *models.Update) error {
		if update == nil || update.Message == nil {
			return nil
		}

		msg := update.Message
		switch {
		case msg.MigrateToChatID != 0:
			_, err := s.RecordChatMigration(ctx, msg.Chat.ID, msg.MigrateToChatID)
			return err
		case msg.MigrateFromChatID != 0:
			_, err := s.RecordChatMigration(ctx, msg.MigrateFromChatID, msg.Chat.ID)
			return err
		}
		cmd := parseCommand(msg.Text, username)

		switch cmd {
		case "/start":
			return handleStart(ctx, b, msg, baseURL, s, delivery, log)
		case "/revoke":
			return handleRevoke(ctx, b, msg, update.ID, baseURL, s, delivery, log)
		case "/ping":
			handlePing(ctx, b, msg, delivery, log)
		}
		return nil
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

func handleStart(ctx context.Context, b *bot.Bot, msg *models.Message, baseURL string, s *store.Store, delivery *Delivery, log *slog.Logger) error {
	token, err := s.GetOrCreateToken(ctx, msg.Chat.ID)
	if err != nil {
		return fmt.Errorf("issue token: %w", err)
	}
	link := fmt.Sprintf("%s/push/%s", baseURL, token)
	reply := "Push URL:\n" + link + "\n\nQuery params:\n- silent: send silently\n- mark: Markdown message\n\nUse /revoke to disable this link."
	if err := delivery.Send(ctx, b.SendMessage, msg.Chat.ID, bot.SendMessageParams{
		Text: reply,
	}); err != nil {
		log.Warn("send start reply failed", "reason", SendErrorReason(err))
	}
	return nil
}

func handleRevoke(ctx context.Context, b *bot.Bot, msg *models.Message, updateID int64, baseURL string, s *store.Store, delivery *Delivery, log *slog.Logger) error {
	token, changed, err := s.RotateToken(ctx, msg.Chat.ID, updateID)
	if err != nil {
		return fmt.Errorf("rotate token: %w", err)
	}
	if !changed {
		return nil
	}
	link := fmt.Sprintf("%s/push/%s", baseURL, token)
	reply := "Old link revoked. New URL:\n" + link + "\n\nQuery params:\n- silent: send silently\n- mark: Markdown message"
	if err := delivery.Send(ctx, b.SendMessage, msg.Chat.ID, bot.SendMessageParams{
		Text: reply,
	}); err != nil {
		log.Warn("send revoke reply failed", "reason", SendErrorReason(err))
	}
	return nil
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
