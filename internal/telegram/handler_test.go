package telegram

import (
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
	if _, ok, err := tokens.ResolveChatID(ctx, original); err != nil || !ok || len(replies) != 0 {
		t.Fatalf("command for another bot changed the link or sent a reply: active=%v replies=%d err=%v", ok, len(replies), err)
	}

	update.Message.Text = "/revoke@Push_Bot"
	if err := command(ctx, tg, update); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := tokens.ResolveChatID(ctx, original); err != nil || ok {
		t.Fatalf("old link remains active: active=%v err=%v", ok, err)
	}
	fresh, err := tokens.GetOrCreateToken(ctx, chatID)
	if err != nil {
		t.Fatal(err)
	}
	if len(replies) != 1 || !strings.Contains(replies[0], baseURL+"/push/"+fresh.String()) {
		t.Fatal("expected a single reply with the active link")
	}
	if err := command(ctx, tg, update); err != nil {
		t.Fatal(err)
	}
	if current, err := tokens.GetOrCreateToken(ctx, chatID); err != nil || current != fresh || len(replies) != 1 {
		t.Fatalf("redelivery changed the active link or sent another reply: replies=%d err=%v", len(replies), err)
	}
}
