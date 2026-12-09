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
		if strings.HasSuffix(r.URL.Path, "/getChatAdministrators") {
			if r.Form.Get("chat_id") != "-42" {
				t.Fatalf("unexpected getChatAdministrators: chat_id=%s", r.Form.Get("chat_id"))
			}
			body := io.NopCloser(strings.NewReader(`{"ok":true,"result":[{"status":"administrator","user":{"id":7}}]}`))
			return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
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
	update := &models.Update{ID: 123, Message: &models.Message{
		Chat: models.Chat{ID: chatID, Type: models.ChatTypeSupergroup},
		From: &models.User{ID: 7},
		Text: "/revoke@other_bot",
	}}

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
	update := &models.Update{ID: 300, Message: &models.Message{
		Chat: models.Chat{ID: chatID, Type: models.ChatTypePrivate},
		From: &models.User{ID: 7},
		Text: "/start",
	}}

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

	update := &models.Update{ID: 200, Message: &models.Message{
		Chat: models.Chat{ID: 42, Type: models.ChatTypePrivate},
		From: &models.User{ID: 7},
		Text: "/help",
	}}
	if err := command(ctx, tg, update); err != nil {
		t.Fatal(err)
	}
	if len(replies) != 1 {
		t.Fatalf("got %d replies, want one", len(replies))
	}
	for _, want := range []string{
		"- /start: show this chat's push URL (administrators create or restore it)",
		"- /revoke: revoke the current URL and issue a new one",
		"- /ping: check message delivery",
		"POST " + baseURL + "/push?token=<token>",
		"with header \"Authorization: Bearer <token>\"",
		"In group chats, only administrators can create, revoke, or restore the push link. Other members can view the current link with /start.",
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

func TestGroupStartFollowsAdministratorGate(t *testing.T) {
	ctx := t.Context()
	tokens, err := store.Open(ctx, filepath.Join(t.TempDir(), "group_start.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tokens.Close()

	const chatID int64 = -42
	const baseURL = "https://push.example.com"
	var replies []string
	fetches := 0
	client := &http.Client{Transport: telegramTransport(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseMultipartForm(1024); err != nil {
			t.Fatal(err)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChatAdministrators"):
			fetches++
			if r.Form.Get("chat_id") != "-42" {
				t.Fatalf("unexpected getChatAdministrators: chat_id=%s", r.Form.Get("chat_id"))
			}
			body := io.NopCloser(strings.NewReader(
				`{"ok":true,"result":[{"status":"creator","user":{"id":9}},{"status":"administrator","user":{"id":8}}]}`))
			return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			replies = append(replies, r.Form.Get("text"))
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
		}
		t.Fatalf("unexpected Telegram call: %s", r.URL.Path)
		return nil, nil
	})}
	tg, err := bot.New("123:synthetic", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, client))
	if err != nil {
		t.Fatal(err)
	}
	command := CommandHandler(baseURL, "push_bot", tokens, NewDelivery(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	groupStart := func(userID int64) *models.Update {
		return &models.Update{ID: 600, Message: &models.Message{
			Chat: models.Chat{ID: chatID, Type: models.ChatTypeSupergroup},
			From: &models.User{ID: userID},
			Text: "/start",
		}}
	}

	// A member cannot create the link.
	if err := command(ctx, tg, groupStart(7)); err != nil {
		t.Fatal(err)
	}
	if _, found, err := tokens.FindChatLink(ctx, chatID); err != nil || found {
		t.Fatalf("member start issued a link: found=%t err=%v", found, err)
	}
	if len(replies) != 1 || !strings.Contains(replies[0], "Only administrators can create one with /start.") {
		t.Fatalf("unexpected member reply: %q", replies[0])
	}
	if fetches != 1 {
		t.Fatalf("got %d administrator fetches, want one", fetches)
	}

	// An administrator creates it; the fetched list is reused.
	if err := command(ctx, tg, groupStart(8)); err != nil {
		t.Fatal(err)
	}
	link, found, err := tokens.FindChatLink(ctx, chatID)
	if err != nil || !found || link.Disabled {
		t.Fatalf("admin start did not create an active link: found=%t disabled=%t err=%v", found, link.Disabled, err)
	}
	if len(replies) != 2 || !strings.Contains(replies[1], baseURL+"/push?token="+link.Token.String()) {
		t.Fatalf("admin reply missing the link: %q", replies[1])
	}

	// A member can read a disabled link but cannot restore it.
	if _, err := tokens.DisableChatTokens(ctx, chatID); err != nil {
		t.Fatal(err)
	}
	if err := command(ctx, tg, groupStart(7)); err != nil {
		t.Fatal(err)
	}
	if len(replies) != 3 ||
		!strings.Contains(replies[2], baseURL+"/push?token="+link.Token.String()) ||
		!strings.Contains(replies[2], "This link is disabled.") {
		t.Fatalf("member reply missing the disabled link: %q", replies[2])
	}
	if _, status, err := tokens.ResolveChatID(ctx, link.Token); err != nil || status != store.TokenDisabled {
		t.Fatalf("member start restored a disabled link: status=%d err=%v", status, err)
	}

	// An anonymous administrator manages the link without a member lookup.
	update := &models.Update{ID: 600, Message: &models.Message{
		Chat:       models.Chat{ID: chatID, Type: models.ChatTypeSupergroup},
		SenderChat: &models.Chat{ID: chatID},
		Text:       "/start",
	}}
	if err := command(ctx, tg, update); err != nil {
		t.Fatal(err)
	}
	if _, status, err := tokens.ResolveChatID(ctx, link.Token); err != nil || status != store.TokenActive {
		t.Fatalf("anonymous admin start did not restore the link: status=%d err=%v", status, err)
	}
	if len(replies) != 4 {
		t.Fatalf("got %d replies, want four", len(replies))
	}
	if fetches != 1 {
		t.Fatalf("got %d administrator fetches, want one", fetches)
	}
}

func TestGroupRevokeFollowsAdministratorGate(t *testing.T) {
	ctx := t.Context()
	tokens, err := store.Open(ctx, filepath.Join(t.TempDir(), "group_revoke.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer tokens.Close()

	const groupID int64 = -42
	const baseURL = "https://push.example.com"
	original, err := tokens.GetOrCreateToken(ctx, groupID)
	if err != nil {
		t.Fatal(err)
	}

	var replies []string
	fetches := 0
	lookupFails := false
	client := &http.Client{Transport: telegramTransport(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseMultipartForm(1024); err != nil {
			t.Fatal(err)
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChatAdministrators"):
			if lookupFails {
				body := io.NopCloser(strings.NewReader(`{"ok":false,"error_code":500,"description":"Internal Server Error"}`))
				return &http.Response{StatusCode: http.StatusInternalServerError, Body: body}, nil
			}
			fetches++
			if r.Form.Get("chat_id") != "-42" {
				t.Fatalf("unexpected getChatAdministrators: chat_id=%s", r.Form.Get("chat_id"))
			}
			body := io.NopCloser(strings.NewReader(`{"ok":true,"result":[{"status":"creator","user":{"id":9}}]}`))
			return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
		case strings.HasSuffix(r.URL.Path, "/sendMessage"):
			replies = append(replies, r.Form.Get("text"))
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{"message_id":1}}`))}, nil
		}
		t.Fatalf("unexpected Telegram call: %s", r.URL.Path)
		return nil, nil
	})}
	tg, err := bot.New("123:synthetic", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, client))
	if err != nil {
		t.Fatal(err)
	}
	command := CommandHandler(baseURL, "push_bot", tokens, NewDelivery(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	groupRevoke := func(updateID, userID int64) *models.Update {
		return &models.Update{ID: updateID, Message: &models.Message{
			Chat: models.Chat{ID: groupID, Type: models.ChatTypeSupergroup},
			From: &models.User{ID: userID},
			Text: "/revoke",
		}}
	}

	// An unverifiable sender is denied.
	lookupFails = true
	if err := command(ctx, tg, groupRevoke(700, 7)); err != nil {
		t.Fatal(err)
	}
	if _, status, err := tokens.ResolveChatID(ctx, original); err != nil || status != store.TokenActive {
		t.Fatalf("failed admin check revoked the link: status=%d err=%v", status, err)
	}
	if len(replies) != 1 || !strings.Contains(replies[0], "Only group administrators can revoke this chat's push link.") {
		t.Fatalf("unexpected denial reply: %q", replies[0])
	}

	// The failed lookup is not cached, so a member still gets a fresh denial.
	lookupFails = false
	if err := command(ctx, tg, groupRevoke(701, 7)); err != nil {
		t.Fatal(err)
	}
	if _, status, err := tokens.ResolveChatID(ctx, original); err != nil || status != store.TokenActive {
		t.Fatalf("member revoke changed the link: status=%d err=%v", status, err)
	}
	if len(replies) != 2 || fetches != 1 {
		t.Fatalf("after a failed lookup: replies=%d fetches=%d", len(replies), fetches)
	}

	// The chat owner rotates the link from the cached administrator list.
	if err := command(ctx, tg, groupRevoke(702, 9)); err != nil {
		t.Fatal(err)
	}
	if _, status, err := tokens.ResolveChatID(ctx, original); err != nil || status != store.TokenMissing {
		t.Fatalf("admin revoke left the old link active: status=%d err=%v", status, err)
	}
	fresh, err := tokens.GetOrCreateToken(ctx, groupID)
	if err != nil {
		t.Fatal(err)
	}
	if len(replies) != 3 || !strings.Contains(replies[2], baseURL+"/push?token="+fresh.String()) {
		t.Fatalf("admin reply missing the new link: %q", replies[2])
	}
	if fetches != 1 {
		t.Fatalf("admin revoke refetched administrators: fetches=%d", fetches)
	}

	// Private chats manage their own links without a member lookup.
	privateToken, err := tokens.GetOrCreateToken(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}
	private := &models.Update{ID: 703, Message: &models.Message{
		Chat: models.Chat{ID: 42, Type: models.ChatTypePrivate},
		From: &models.User{ID: 7},
		Text: "/revoke",
	}}
	if err := command(ctx, tg, private); err != nil {
		t.Fatal(err)
	}
	if _, status, err := tokens.ResolveChatID(ctx, privateToken); err != nil || status != store.TokenMissing {
		t.Fatalf("private revoke did not rotate the link: status=%d err=%v", status, err)
	}
	if len(replies) != 4 || !strings.Contains(replies[3], "Old link revoked.") {
		t.Fatalf("unexpected private revoke reply: %q", replies[3])
	}
	if fetches != 1 {
		t.Fatalf("private revoke fetched administrators: fetches=%d", fetches)
	}
}
