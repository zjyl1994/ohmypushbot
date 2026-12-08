package telegram

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"

	"github.com/zjyl1994/ohmypushbot/internal/store"
)

func TestParseCommandChecksBotUsername(t *testing.T) {
	for _, test := range []struct {
		name string
		text string
		want string
	}{
		{"bare command", "/revoke", "/revoke"},
		{"own username", "/revoke@Push_Bot", "/revoke"},
		{"another bot", "/revoke@other_bot", ""},
		{"empty suffix", "/revoke@", ""},
		{"empty text", "", ""},
		{"whitespace only", "   ", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := parseCommand(test.text, "push_bot"); got != test.want {
				t.Fatalf("command = %q, want %q", got, test.want)
			}
		})
	}
}

func TestRevokeCommandStaysCommittedWhenReplyFails(t *testing.T) {
	ctx := t.Context()
	tokens, err := store.Open(ctx, filepath.Join(t.TempDir(), "commands.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tokens.Close()

	const chatID int64 = -42
	const baseURL = "https://push.example.com"
	original, err := tokens.GetOrCreateToken(ctx, chatID)
	if err != nil {
		t.Fatal(err)
	}

	var replies []string
	client := &http.Client{Transport: telegramTransport(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseMultipartForm(1024); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(r.URL.Path, "/sendMessage") || r.Form.Get("chat_id") != "-42" {
			t.Fatalf("unexpected Telegram reply: path=%s chat_id=%s", r.URL.Path, r.Form.Get("chat_id"))
		}
		replies = append(replies, r.Form.Get("text"))
		body := io.NopCloser(strings.NewReader(`{"ok":false,"error_code":403,"description":"Forbidden"}`))
		return &http.Response{StatusCode: http.StatusForbidden, Body: body}, nil
	})}
	tg, err := bot.New("123:synthetic", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, client))
	if err != nil {
		t.Fatal(err)
	}
	command := CommandHandler(baseURL, "push_bot", tokens, NewDelivery(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	update := &models.Update{ID: 123, Message: &models.Message{Chat: models.Chat{ID: chatID}, Text: "/revoke@other_bot"}}

	if err := command(ctx, tg, update); err != nil {
		t.Fatal(err)
	}
	if _, status, err := tokens.ResolveChatID(ctx, original); err != nil || status != store.TokenActive || len(replies) != 0 {
		t.Fatalf("command for another bot changed the link or sent a reply: active=%d replies=%d err=%v", status, len(replies), err)
	}

	update.Message.Text = "/revoke@Push_Bot"
	if err := command(ctx, tg, update); err != nil {
		t.Fatal(err)
	}
	if _, status, err := tokens.ResolveChatID(ctx, original); err != nil || status != store.TokenMissing {
		t.Fatalf("old link remains active: status=%d err=%v", status, err)
	}
	fresh, err := tokens.GetOrCreateToken(ctx, chatID)
	if err != nil {
		t.Fatal(err)
	}
	if len(replies) != 1 || !strings.Contains(replies[0], baseURL+"/push?token="+fresh.String()) {
		t.Fatal("expected a single reply with the active link")
	}
	if err := command(ctx, tg, update); err != nil {
		t.Fatal(err)
	}
	if current, err := tokens.GetOrCreateToken(ctx, chatID); err != nil || current != fresh || len(replies) != 1 {
		t.Fatalf("redelivery changed the active link or sent another reply: replies=%d err=%v", len(replies), err)
	}
}

func TestStartCommandRepliesWithLinkAndBearerHint(t *testing.T) {
	ctx := t.Context()
	tokens, err := store.Open(ctx, filepath.Join(t.TempDir(), "start.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tokens.Close()

	const chatID int64 = 42
	const baseURL = "https://push.example.com"
	var replies []string
	var refuse bool
	client := &http.Client{Transport: telegramTransport(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseMultipartForm(1024); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(r.URL.Path, "/sendMessage") {
			t.Fatalf("unexpected Telegram call: %s", r.URL.Path)
		}
		replies = append(replies, r.Form.Get("text"))
		if refuse {
			body := io.NopCloser(strings.NewReader(`{"ok":false,"error_code":403,"description":"Forbidden"}`))
			return &http.Response{StatusCode: http.StatusForbidden, Body: body}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
	})}
	tg, err := bot.New("123:synthetic", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, client))
	if err != nil {
		t.Fatal(err)
	}
	command := CommandHandler(baseURL, "push_bot", tokens, NewDelivery(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	update := &models.Update{ID: 300, Message: &models.Message{Chat: models.Chat{ID: chatID}, Text: "/start"}}

	if err := command(ctx, tg, update); err != nil {
		t.Fatal(err)
	}
	token, err := tokens.GetOrCreateToken(ctx, chatID)
	if err != nil {
		t.Fatal(err)
	}
	link := baseURL + "/push?token=" + token.String()
	if len(replies) != 1 || !strings.Contains(replies[0], link) ||
		!strings.Contains(replies[0], `"Authorization: Bearer `+token.String()) {
		t.Fatalf("unexpected start reply: %q", replies[0])
	}

	// A refused reply must not fail the command; the token stays issued.
	refuse = true
	if err := command(ctx, tg, update); err != nil {
		t.Fatalf("refused reply failed the command: %v", err)
	}
	if len(replies) != 2 {
		t.Fatalf("got %d replies, want two attempts", len(replies))
	}
	if current, err := tokens.GetOrCreateToken(ctx, chatID); err != nil || current != token {
		t.Fatalf("refused reply changed the issued token: %v", err)
	}
}

func TestPingCommandRepliesToTheMessage(t *testing.T) {
	ctx := t.Context()
	tokens, err := store.Open(ctx, filepath.Join(t.TempDir(), "ping.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tokens.Close()

	const chatID int64 = 42
	var replies []string
	var refuse bool
	client := &http.Client{Transport: telegramTransport(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseMultipartForm(1024); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(r.URL.Path, "/sendMessage") {
			t.Fatalf("unexpected Telegram call: %s", r.URL.Path)
		}
		if r.Form.Get("text") != "Pong!" || !strings.Contains(r.Form.Get("reply_parameters"), `"message_id":300`) {
			t.Fatalf("unexpected ping reply: text=%q reply_parameters=%q", r.Form.Get("text"), r.Form.Get("reply_parameters"))
		}
		replies = append(replies, r.Form.Get("text"))
		if refuse {
			body := io.NopCloser(strings.NewReader(`{"ok":false,"error_code":403,"description":"Forbidden"}`))
			return &http.Response{StatusCode: http.StatusForbidden, Body: body}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
	})}
	tg, err := bot.New("123:synthetic", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, client))
	if err != nil {
		t.Fatal(err)
	}
	command := CommandHandler("https://push.example.com", "push_bot", tokens, NewDelivery(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	update := &models.Update{ID: 301, Message: &models.Message{Chat: models.Chat{ID: chatID}, Text: "/ping", ID: 300}}
	if err := command(ctx, tg, update); err != nil {
		t.Fatal(err)
	}
	if len(replies) != 1 {
		t.Fatalf("got %d replies, want one", len(replies))
	}

	// A refused reply must not fail the command.
	refuse = true
	if err := command(ctx, tg, update); err != nil {
		t.Fatalf("refused reply failed the command: %v", err)
	}
	if len(replies) != 2 {
		t.Fatalf("got %d replies, want two attempts", len(replies))
	}
}

func TestCommandHandlerRecordsMigrationServiceMessages(t *testing.T) {
	ctx := t.Context()
	tokens, err := store.Open(ctx, filepath.Join(t.TempDir(), "service.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tokens.Close()

	client := &http.Client{Transport: telegramTransport(func(r *http.Request) (*http.Response, error) {
		return nil, errors.New("no Telegram reply is expected for a service message")
	})}
	tg, err := bot.New("123:synthetic", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, client))
	if err != nil {
		t.Fatal(err)
	}
	command := CommandHandler("https://push.example.com", "push_bot", tokens, NewDelivery(), slog.New(slog.NewTextHandler(io.Discard, nil)))

	// Group upgrade: the service message arrives in the old chat.
	const upgraded, upgradedTo int64 = -42, -1000000042
	oldToken, err := tokens.GetOrCreateToken(ctx, upgraded)
	if err != nil {
		t.Fatal(err)
	}
	update := &models.Update{ID: 400, Message: &models.Message{Chat: models.Chat{ID: upgraded}, MigrateToChatID: upgradedTo}}
	if err := command(ctx, tg, update); err != nil {
		t.Fatal(err)
	}
	if chat, status, err := tokens.ResolveChatID(ctx, oldToken); err != nil || status != store.TokenActive || chat != upgradedTo {
		t.Fatalf("migrate_to message did not move the link: chat=%d status=%d err=%v", chat, status, err)
	}

	// The same service message can also arrive in the new chat.
	const from, to int64 = -50, -1000000000050
	fromToken, err := tokens.GetOrCreateToken(ctx, from)
	if err != nil {
		t.Fatal(err)
	}
	update = &models.Update{ID: 401, Message: &models.Message{Chat: models.Chat{ID: to}, MigrateFromChatID: from}}
	if err := command(ctx, tg, update); err != nil {
		t.Fatal(err)
	}
	if chat, status, err := tokens.ResolveChatID(ctx, fromToken); err != nil || status != store.TokenActive || chat != to {
		t.Fatalf("migrate_from message did not move the link: chat=%d status=%d err=%v", chat, status, err)
	}
}

func TestHelpCommandDocumentsLinksAndCommands(t *testing.T) {
	ctx := t.Context()
	tokens, err := store.Open(ctx, filepath.Join(t.TempDir(), "help.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tokens.Close()

	const baseURL = "https://push.example.com"
	var replies []string
	var refuse bool
	client := &http.Client{Transport: telegramTransport(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseMultipartForm(1024); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(r.URL.Path, "/sendMessage") {
			t.Fatalf("unexpected Telegram call: %s", r.URL.Path)
		}
		replies = append(replies, r.Form.Get("text"))
		if refuse {
			body := io.NopCloser(strings.NewReader(`{"ok":false,"error_code":403,"description":"Forbidden"}`))
			return &http.Response{StatusCode: http.StatusForbidden, Body: body}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
	})}
	tg, err := bot.New("123:synthetic", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, client))
	if err != nil {
		t.Fatal(err)
	}
	command := CommandHandler(baseURL, "push_bot", tokens, NewDelivery(), slog.New(slog.NewTextHandler(io.Discard, nil)))

	update := &models.Update{ID: 200, Message: &models.Message{Chat: models.Chat{ID: 42}, Text: "/help"}}
	if err := command(ctx, tg, update); err != nil {
		t.Fatal(err)
	}
	if len(replies) != 1 {
		t.Fatalf("got %d replies, want one", len(replies))
	}
	for _, want := range []string{
		"- /start: show this chat's push URL (restores a disabled link)",
		"- /revoke: revoke the current URL and issue a new one",
		"- /ping: check message delivery",
		"POST " + baseURL + "/push?token=<token>",
		"with header \"Authorization: Bearer <token>\"",
	} {
		if !strings.Contains(replies[0], want) {
			t.Fatalf("help reply missing %q:\n%s", want, replies[0])
		}
	}

	// A refused reply must not fail the command.
	refuse = true
	if err := command(ctx, tg, update); err != nil {
		t.Fatalf("refused reply failed the command: %v", err)
	}
	if len(replies) != 2 {
		t.Fatalf("got %d replies, want two attempts", len(replies))
	}
}
