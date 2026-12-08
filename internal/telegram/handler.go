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
		case "/help":
			handleHelp(ctx, b, msg, baseURL, delivery, log)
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
	reply := pushLinkReply("Push URL:\n", baseURL, token) +
		"\n\nUse /revoke to rotate this link. Send /start again to restore a disabled link."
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
	reply := pushLinkReply("Old link revoked. New URL:\n", baseURL, token)
	if err := delivery.Send(ctx, b.SendMessage, msg.Chat.ID, bot.SendMessageParams{
		Text: reply,
	}); err != nil {
		log.Warn("send revoke reply failed", "reason", SendErrorReason(err))
	}
	return nil
}

func handleHelp(ctx context.Context, b *bot.Bot, msg *models.Message, baseURL string, delivery *Delivery, log *slog.Logger) {
	reply := "Commands:\n" +
		"- /start: show this chat's push URL (restores a disabled link)\n" +
		"- /revoke: revoke the current URL and issue a new one\n" +
		"- /ping: check message delivery\n\n" +
		"POST " + baseURL + "/push?token=<token>, or POST " + baseURL + "/push " +
		"with header \"Authorization: Bearer <token>\".\n" +
		"Optional query params: silent, mark."
	if err := delivery.Send(ctx, b.SendMessage, msg.Chat.ID, bot.SendMessageParams{
		Text: reply,
	}); err != nil {
		log.Warn("send help reply failed", "reason", SendErrorReason(err))
	}
}

// pushLinkReply documents a link. The token is repeated in the header form so
// callers that must not put credentials in the URL have a copy-paste variant.
func pushLinkReply(prefix, baseURL string, token store.PushToken) string {
	return prefix + fmt.Sprintf("%s/push?token=%s\n\n", baseURL, token) +
		"Query params:\n- silent: send silently\n- mark: Markdown message\n\n" +
		fmt.Sprintf("Header form: POST %s/push with \"Authorization: Bearer %s\".", baseURL, token)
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
