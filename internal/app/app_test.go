package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/go-telegram/bot"
)

func TestSafeTelegramErrorOmitsUpstreamDetails(t *testing.T) {
	for _, tt := range []struct {
		name, reason string
		upstream     error
	}{
		{"unauthorized", "unauthorized", fmt.Errorf("%w: synthetic-token", bot.ErrorUnauthorized)},
		{"bad request", "request rejected", fmt.Errorf("%w: private message", bot.ErrorBadRequest)},
		{"conflict", "conflict", bot.ErrorConflict},
		{"deadline", "request canceled or timed out", context.DeadlineExceeded},
		{"transport failure", "Telegram API failure", &url.Error{
			Op: "Post", URL: "https://api.telegram.org/botsynthetic-token/sendMessage",
			Err: errors.New("connection closed"),
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const action = "register Telegram webhook"
			got := safeTelegramError(action, tt.upstream).Error()
			if want := action + ": " + tt.reason; got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}
