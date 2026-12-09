package telegram

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

func newAdminTestBot(t *testing.T, fetches *int, fail bool) *bot.Bot {
	t.Helper()
	client := &http.Client{Transport: telegramTransport(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseMultipartForm(1024); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(r.URL.Path, "/getChatAdministrators") {
			t.Fatalf("unexpected Telegram call: %s", r.URL.Path)
		}
		if fail {
			body := io.NopCloser(strings.NewReader(`{"ok":false,"error_code":500,"description":"Internal Server Error"}`))
			return &http.Response{StatusCode: http.StatusInternalServerError, Body: body}, nil
		}
		*fetches++
		body := io.NopCloser(strings.NewReader(
			`{"ok":true,"result":[{"status":"creator","user":{"id":9}},{"status":"administrator","user":{"id":8}}]}`))
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	})}
	tg, err := bot.New("123:synthetic", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, client))
	if err != nil {
		t.Fatal(err)
	}
	return tg
}

func TestAdminGateCachesTheChatAdministratorList(t *testing.T) {
	ctx := t.Context()
	fetches := 0
	tg := newAdminTestBot(t, &fetches, false)
	gate := newAdminGate()
	groupMsg := func(userID int64) *models.Message {
		return &models.Message{
			Chat: models.Chat{ID: -42, Type: models.ChatTypeSupergroup},
			From: &models.User{ID: userID},
		}
	}

	for _, test := range []struct {
		userID int64
		want   bool
	}{
		{9, true},  // owner
		{8, true},  // administrator
		{7, false}, // regular member
	} {
		admin, err := gate.isAdmin(ctx, tg, groupMsg(test.userID))
		if err != nil || admin != test.want {
			t.Fatalf("isAdmin(user %d) = %t, want %t: err=%v", test.userID, admin, test.want, err)
		}
	}
	if fetches != 1 {
		t.Fatalf("got %d administrator fetches, want one", fetches)
	}

	// Private chats and anonymous administrators never touch the list.
	private := &models.Message{Chat: models.Chat{ID: 42, Type: models.ChatTypePrivate}, From: &models.User{ID: 7}}
	if admin, err := gate.isAdmin(ctx, tg, private); err != nil || !admin {
		t.Fatalf("private chat denied: admin=%t err=%v", admin, err)
	}
	anonymous := &models.Message{
		Chat:       models.Chat{ID: -42, Type: models.ChatTypeSupergroup},
		SenderChat: &models.Chat{ID: -42},
	}
	if admin, err := gate.isAdmin(ctx, tg, anonymous); err != nil || !admin {
		t.Fatalf("anonymous admin denied: admin=%t err=%v", admin, err)
	}
	if fetches != 1 {
		t.Fatalf("shortcuts fetched administrators: fetches=%d", fetches)
	}

	// An expired entry forces a single refetch.
	gate.ttl = 0
	admin, err := gate.isAdmin(ctx, tg, groupMsg(8))
	if err != nil || !admin || fetches != 2 {
		t.Fatalf("expired entry: admin=%t fetches=%d err=%v", admin, fetches, err)
	}
}

func TestAdminGateFailsClosedWithoutCaching(t *testing.T) {
	ctx := t.Context()
	fetches := 0
	tg := newAdminTestBot(t, &fetches, true)
	gate := newAdminGate()
	msg := &models.Message{
		Chat: models.Chat{ID: -42, Type: models.ChatTypeSupergroup},
		From: &models.User{ID: 8},
	}

	if admin, err := gate.isAdmin(ctx, tg, msg); err == nil || admin {
		t.Fatalf("failed lookup reported admin=%t with err=%v", admin, err)
	}

	// The failure is not cached: a healthy retry fetches again.
	tg = newAdminTestBot(t, &fetches, false)
	admin, err := gate.isAdmin(ctx, tg, msg)
	if err != nil || !admin || fetches != 1 {
		t.Fatalf("retry after failure: admin=%t fetches=%d err=%v", admin, fetches, err)
	}
}
