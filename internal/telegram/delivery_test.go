package telegram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf16"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

func TestDeliveryPacesPerBotAndChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		delivery := NewDelivery()
		start := time.Now()
		send := func(context.Context, *bot.SendMessageParams) (*models.Message, error) { return nil, nil }
		for _, step := range []struct {
			chat int64
			at   time.Duration
		}{
			{-42, 0},
			{7, broadcastInterval},
			{7, broadcastInterval + time.Second},
			{-42, 3 * time.Second},
		} {
			if err := delivery.Send(t.Context(), send, step.chat, bot.SendMessageParams{Text: "test"}); err != nil {
				t.Fatal(err)
			}
			if got := time.Since(start); got != step.at {
				t.Fatalf("chat %d sent at %s, want %s", step.chat, got, step.at)
			}
		}
	})
}

func TestDeliveryRetriesExplicitTelegramRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		delivery := NewDelivery()
		start := time.Now()
		attempts := 0
		send := func(context.Context, *bot.SendMessageParams) (*models.Message, error) {
			attempts++
			if attempts == 1 {
				return nil, fmt.Errorf("send: %w", &bot.TooManyRequestsError{RetryAfter: 5})
			}
			return nil, nil
		}
		if err := delivery.Send(t.Context(), send, 1, bot.SendMessageParams{Text: "test"}); err != nil {
			t.Fatal(err)
		}
		if attempts != 2 || time.Since(start) != 5*time.Second {
			t.Fatalf("got %d attempts over %s, want 2 over 5s", attempts, time.Since(start))
		}
	})
}

func TestDeliveryKeepsCooldownWhenRetryExceedsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		delivery := NewDelivery()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		attempts := 0
		send := func(context.Context, *bot.SendMessageParams) (*models.Message, error) {
			attempts++
			if attempts == 1 {
				return nil, &bot.TooManyRequestsError{RetryAfter: 5}
			}
			return nil, nil
		}
		if err := delivery.Send(ctx, send, 1, bot.SendMessageParams{Text: "first"}); SendErrorReason(err) != "rate_limited" {
			t.Fatalf("unexpected error: %v", err)
		}
		start := time.Now()
		if err := delivery.Send(t.Context(), send, 2, bot.SendMessageParams{Text: "second"}); err != nil {
			t.Fatal(err)
		}
		if attempts != 2 || time.Since(start) != 5*time.Second {
			t.Fatalf("shared cooldown ignored: attempts=%d delay=%s", attempts, time.Since(start))
		}
	})
}

func TestDeliveryDoesNotRetryAmbiguousTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		send := func(ctx context.Context, _ *bot.SendMessageParams) (*models.Message, error) {
			attempts++
			<-ctx.Done()
			return nil, ctx.Err()
		}
		err := NewDelivery().Send(t.Context(), send, 1, bot.SendMessageParams{Text: "test"})
		if attempts != 1 || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("attempts=%d error=%v", attempts, err)
		}
	})
}

func TestDeliveryFallsBackOnMarkdownRejection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempted []bot.SendMessageParams
		send := func(_ context.Context, params *bot.SendMessageParams) (*models.Message, error) {
			attempted = append(attempted, *params)
			if len(attempted) == 1 {
				return nil, fmt.Errorf("%w: can't parse entities", bot.ErrorBadRequest)
			}
			return nil, nil
		}
		job := SendJob{ChatID: 1, Text: "invalid *", PlainText: "original", ParseMode: models.ParseModeMarkdown, DisableNotification: true}
		if err := NewDelivery().SendPush(t.Context(), send, job); err != nil {
			t.Fatal(err)
		}
		if len(attempted) != 2 || attempted[0].Text != job.Text || attempted[0].ParseMode != job.ParseMode ||
			attempted[1].Text != job.PlainText || attempted[1].ParseMode != "" ||
			!attempted[1].DisableNotification || attempted[1].ChatID != job.ChatID {
			t.Fatalf("unexpected attempts: %+v", attempted)
		}
	})
}

func TestLimitPlainText(t *testing.T) {
	for _, test := range []struct {
		name  string
		input string
		want  string
	}{
		{"exact limit", strings.Repeat("😀", 2048), strings.Repeat("😀", 2048)},
		{"emoji overflow", strings.Repeat("😀", 2049), strings.Repeat("😀", 2047) + "…"},
		{"ascii overflow", strings.Repeat("a", 4097), strings.Repeat("a", 4095) + "…"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := limitPlainText(test.input)
			if got != test.want || len(utf16.Encode([]rune(got))) > maxPlainTextUnits {
				t.Fatalf("unexpected truncated length: %d UTF-16 units", len(utf16.Encode([]rune(got))))
			}
		})
	}
}

type telegramTransport func(*http.Request) (*http.Response, error)

func (f telegramTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestDeliveryHandlesTelegramSDKResponses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		replies := []struct {
			code int
			body string
			mode string
			text string
			at   time.Duration
		}{
			{429, `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":5}}`, "MarkdownV2", "broken *", 0},
			{400, `{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities"}`, "MarkdownV2", "broken *", 5 * time.Second},
			{200, `{"ok":true,"result":{"message_id":1}}`, "", "original *", 6 * time.Second},
		}
		calls := 0
		client := &http.Client{Transport: telegramTransport(func(r *http.Request) (*http.Response, error) {
			if calls == len(replies) {
				t.Fatal("unexpected Telegram API attempt")
			}
			if err := r.ParseMultipartForm(1024); err != nil {
				t.Fatal(err)
			}
			reply := replies[calls]
			calls++
			if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/sendMessage") ||
				r.Form.Get("chat_id") != "42" || r.Form.Get("text") != reply.text ||
				r.Form.Get("parse_mode") != reply.mode || r.Form.Get("disable_notification") != "true" ||
				time.Since(start) != reply.at {
				t.Fatalf("unexpected Telegram request at %s: %v", time.Since(start), r.Form)
			}
			return &http.Response{StatusCode: reply.code, Body: io.NopCloser(strings.NewReader(reply.body))}, nil
		})}
		tg, err := bot.New("123:synthetic", bot.WithSkipGetMe(), bot.WithHTTPClient(time.Minute, client))
		if err != nil {
			t.Fatal(err)
		}
		job := SendJob{
			ChatID: 42, Text: "broken *", PlainText: "original *",
			ParseMode: models.ParseModeMarkdown, DisableNotification: true,
		}
		if err := NewDelivery().SendPush(t.Context(), tg.SendMessage, job); err != nil {
			t.Fatal(err)
		}
		if calls != len(replies) {
			t.Fatalf("got %d attempts, want %d", calls, len(replies))
		}
	})
}

func TestDeliveryConvertsRejectedNativeCandidate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var texts []string
		send := func(_ context.Context, params *bot.SendMessageParams) (*models.Message, error) {
			texts = append(texts, params.Text)
			if len(texts) == 1 {
				return nil, fmt.Errorf("%w: can't parse entities", bot.ErrorBadRequest)
			}
			return nil, nil
		}
		original := `**Title** escaped\. Also reserved!`
		job := SendJob{ChatID: 1, Text: SmartConvert(original), PlainText: original, ParseMode: models.ParseModeMarkdown}
		if err := NewDelivery().SendPush(t.Context(), send, job); err != nil {
			t.Fatal(err)
		}
		if len(texts) != 2 || texts[0] != original || texts[1] != `*Title* escaped\. Also reserved\!` {
			t.Fatalf("unexpected attempts: %q", texts)
		}
	})
}

func TestDeliveryPreservesSourceAfterBothMarkdownAttemptsFail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const original = "**Title** escaped\\.\n\n- first\n- second!"
		const converted = "*Title* escaped\\.\n\n• first\n• second\\!"
		want := []struct {
			text string
			mode models.ParseMode
			err  error
		}{
			{original, models.ParseModeMarkdown, fmt.Errorf("%w: can't parse entities", bot.ErrorBadRequest)},
			{converted, models.ParseModeMarkdown, fmt.Errorf("%w: message is too long", bot.ErrorBadRequest)},
			{original, "", nil},
		}

		attempts := 0
		send := func(_ context.Context, params *bot.SendMessageParams) (*models.Message, error) {
			if attempts >= len(want) {
				t.Fatal("too many send attempts")
			}
			step := want[attempts]
			attempts++
			if params.Text != step.text || params.ParseMode != step.mode ||
				params.ChatID != int64(-42) || !params.DisableNotification {
				t.Fatalf("unexpected send attempt %d: %+v", attempts, params)
			}
			return nil, step.err
		}
		job := SendJob{
			ChatID: -42, Text: SmartConvert(original), PlainText: original,
			ParseMode: models.ParseModeMarkdown, DisableNotification: true,
		}
		if err := NewDelivery().SendPush(t.Context(), send, job); err != nil {
			t.Fatal(err)
		}
		if attempts != len(want) {
			t.Fatalf("got %d send attempts, want %d", attempts, len(want))
		}
	})
}

func TestDeliveryStopsRetryingAfterSecondRateLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		send := func(context.Context, *bot.SendMessageParams) (*models.Message, error) {
			attempts++
			return nil, &bot.TooManyRequestsError{RetryAfter: 2}
		}
		err := NewDelivery().Send(t.Context(), send, 1, bot.SendMessageParams{Text: "notification"})
		if attempts != 2 || SendErrorReason(err) != "rate_limited" {
			t.Fatalf("expected two attempts and a classified rate limit, got %d attempts and %v", attempts, err)
		}
	})
}

func TestDeliveryDoesNotDowngradeUnrelatedBadRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		send := func(context.Context, *bot.SendMessageParams) (*models.Message, error) {
			attempts++
			return nil, fmt.Errorf("%w: chat not found", bot.ErrorBadRequest)
		}
		job := SendJob{ChatID: 1, Text: "*title*", PlainText: "**title**", ParseMode: models.ParseModeMarkdown}
		err := NewDelivery().SendPush(t.Context(), send, job)
		if attempts != 1 || SendErrorReason(err) != "bad_request" {
			t.Fatalf("expected one attempt and a classified bad request, got %d attempts and %v", attempts, err)
		}
	})
}

func TestDeliveryRetriesOnceForExplicitChatMigration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const oldChat, newChat int64 = -42, -1000000042
		var destinations []int64
		send := func(_ context.Context, params *bot.SendMessageParams) (*models.Message, error) {
			if params.Text != "*hello*" || params.ParseMode != models.ParseModeMarkdown || !params.DisableNotification {
				t.Fatalf("migration altered the message: %+v", params)
			}
			destinations = append(destinations, params.ChatID.(int64))
			return nil, &bot.MigrateError{MigrateToChatID: int(newChat)}
		}
		migrations := 0
		migrate := func(_ context.Context, from, to int64) (int64, error) {
			migrations++
			if from != oldChat || to != newChat {
				t.Fatalf("unexpected migration %d -> %d", from, to)
			}
			return to, nil
		}
		job := SendJob{ChatID: oldChat, Text: "*hello*", ParseMode: models.ParseModeMarkdown, DisableNotification: true}
		err := NewDelivery().SendMigratingPush(t.Context(), send, job, migrate)
		if migrations != 1 || len(destinations) != 2 || destinations[0] != oldChat || destinations[1] != newChat ||
			SendErrorReason(err) != "chat_migrated" {
			t.Fatalf("migration was not bounded: attempts=%v migrations=%d err=%v", destinations, migrations, err)
		}
	})
}

func TestDeliveryReportsForbiddenChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		send := func(context.Context, *bot.SendMessageParams) (*models.Message, error) {
			return nil, fmt.Errorf("%w: bot was kicked", bot.ErrorForbidden)
		}
		job := SendJob{ChatID: -42, Text: "blocked"}
		err := NewDelivery().SendPush(t.Context(), send, job)
		forbidden, ok := errors.AsType[*ForbiddenChatError](err)
		if !ok || forbidden.ChatID != -42 || SendErrorReason(err) != "forbidden" ||
			!strings.Contains(err.Error(), "kicked") {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestDeliveryReportsForbiddenChatAfterMigration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const oldChat, newChat int64 = -42, -1000000042
		send := func(_ context.Context, params *bot.SendMessageParams) (*models.Message, error) {
			if params.ChatID.(int64) == oldChat {
				return nil, &bot.MigrateError{MigrateToChatID: int(newChat)}
			}
			return nil, fmt.Errorf("%w: bot was kicked", bot.ErrorForbidden)
		}
		migrate := func(_ context.Context, from, to int64) (int64, error) { return to, nil }
		job := SendJob{ChatID: oldChat, Text: "blocked"}
		err := NewDelivery().SendMigratingPush(t.Context(), send, job, migrate)
		forbidden, ok := errors.AsType[*ForbiddenChatError](err)
		if !ok || forbidden.ChatID != newChat || SendErrorReason(err) != "forbidden" {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestDeliveryReadyAtReportsPacing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		delivery := NewDelivery()
		send := func(context.Context, *bot.SendMessageParams) (*models.Message, error) { return nil, nil }
		start := time.Now()
		if err := delivery.Send(t.Context(), send, 7, bot.SendMessageParams{Text: "test"}); err != nil {
			t.Fatal(err)
		}
		if got := delivery.ReadyAt(7); !got.Equal(start.Add(chatInterval)) {
			t.Fatalf("chat 7 ready at %s, want %s", got, start.Add(chatInterval))
		}
		if got := delivery.ReadyAt(8); !got.Equal(start.Add(broadcastInterval)) {
			t.Fatalf("chat 8 ready at %s, want %s", got, start.Add(broadcastInterval))
		}
	})
}

func TestDeliveryCancelDuringWaitReturnsCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		delivery := NewDelivery()
		deliver := func(context.Context, *bot.SendMessageParams) (*models.Message, error) { return nil, nil }
		if err := delivery.Send(t.Context(), deliver, 1, bot.SendMessageParams{Text: "first"}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			time.Sleep(chatInterval / 2)
			cancel()
		}()
		unreachable := func(context.Context, *bot.SendMessageParams) (*models.Message, error) {
			t.Fatal("send should not be reached")
			return nil, nil
		}
		err := delivery.Send(ctx, unreachable, 1, bot.SendMessageParams{Text: "second"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled wait returned %v", err)
		}
	})
}

func TestSendErrorReasonClassification(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want string
	}{
		{"canceled", context.Canceled, "canceled"},
		{"deadline", context.DeadlineExceeded, "timeout"},
		{"forbidden", bot.ErrorForbidden, "forbidden"},
		{"unauthorized", fmt.Errorf("%w: token revoked", bot.ErrorUnauthorized), "unauthorized"},
		{"formatting", fmt.Errorf("%w: can't parse entities", bot.ErrorBadRequest), "formatting"},
		{"bad request", fmt.Errorf("%w: chat not found", bot.ErrorBadRequest), "bad_request"},
		{"rate limited", &bot.TooManyRequestsError{RetryAfter: 1}, "rate_limited"},
		{"migrated", &bot.MigrateError{}, "chat_migrated"},
		{"transport failure", errors.New("connection reset"), "telegram_api_failure"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := SendErrorReason(tt.err); got != tt.want {
				t.Fatalf("SendErrorReason(%v) = %q, want %q", tt.err, got, tt.want)
			}
		})
	}
}
