package telegram

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	lru "github.com/hashicorp/golang-lru/v2"
)

const (
	broadcastInterval = time.Second / 25
	chatInterval      = time.Second
	groupInterval     = 3 * time.Second
	apiTimeout        = 10 * time.Second
	deliveryTimeout   = 30 * time.Second
	maxPlainTextUnits = 4096
)

type sendMessage func(context.Context, *bot.SendMessageParams) (*models.Message, error)

// Delivery coordinates Telegram rate limits across push workers and command replies.
type Delivery struct {
	mu       sync.Mutex
	nextSend time.Time
	cooldown time.Time
	chats    *lru.Cache[int64, time.Time]
}

func NewDelivery() *Delivery {
	chats, _ := lru.New[int64, time.Time](10000)
	return &Delivery{chats: chats}
}

// ReadyAt estimates the next send slot without reserving it.
func (d *Delivery) ReadyAt(chatID int64) time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.readyAt(chatID)
}

// readyAt requires d.mu.
func (d *Delivery) readyAt(chatID int64) time.Time {
	chatNext, _ := d.chats.Peek(chatID)
	ready := d.nextSend
	if d.cooldown.After(ready) {
		ready = d.cooldown
	}
	if chatNext.After(ready) {
		ready = chatNext
	}
	return ready
}

func (d *Delivery) reserve(chatID int64) time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()

	now := time.Now()
	ready := d.readyAt(chatID)
	if now.Before(ready) {
		return ready.Sub(now)
	}

	interval := chatInterval
	if chatID < 0 {
		// Apply the group budget to negative chat IDs, including channels.
		interval = groupInterval
	}
	d.nextSend = now.Add(broadcastInterval)
	d.chats.Add(chatID, now.Add(interval))
	return 0
}

func (d *Delivery) wait(ctx context.Context, chatID int64) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		delay := d.reserve(chatID)
		if delay == 0 {
			return nil
		}
		if deadline, ok := ctx.Deadline(); ok && delay >= time.Until(deadline) {
			return context.DeadlineExceeded
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (d *Delivery) pause(seconds int) time.Time {
	seconds = max(seconds, 1)
	delay := time.Duration(min(int64(seconds), math.MaxInt64/int64(time.Second))) * time.Second
	until := time.Now().Add(delay)
	d.mu.Lock()
	defer d.mu.Unlock()
	if until.After(d.cooldown) {
		d.cooldown = until
	}
	return d.cooldown
}

func (d *Delivery) Send(ctx context.Context, send sendMessage, chatID int64, params bot.SendMessageParams) error {
	ctx, stop := context.WithTimeout(ctx, deliveryTimeout)
	defer stop()
	params.ChatID = chatID
	for attempt := 0; ; attempt++ {
		if err := d.wait(ctx, chatID); err != nil {
			return err
		}
		attemptCtx, cancel := context.WithTimeout(ctx, apiTimeout)
		_, err := send(attemptCtx, &params)
		cancel()

		limited, ok := errors.AsType[*bot.TooManyRequestsError](err)
		if !ok {
			return err
		}
		until := d.pause(limited.RetryAfter)
		deadline, hasDeadline := ctx.Deadline()
		if attempt == 1 || (hasDeadline && !until.Before(deadline)) {
			return err
		}
	}
}

// ForbiddenChatError reports a definitive Telegram refusal to deliver to a
// chat. It carries the chat ID that was rejected so callers can stop
// accepting pushes for the links pointing at it.
type ForbiddenChatError struct {
	ChatID int64
	err    error
}

func (e *ForbiddenChatError) Error() string { return e.err.Error() }
func (e *ForbiddenChatError) Unwrap() error { return e.err }

// forbiddenChatError keeps the rejected chat ID with a definitive refusal.
func forbiddenChatError(chatID int64, err error) error {
	if errors.Is(err, bot.ErrorForbidden) {
		return &ForbiddenChatError{ChatID: chatID, err: err}
	}
	return err
}

func (d *Delivery) SendPush(ctx context.Context, send sendMessage, job SendJob) error {
	params := bot.SendMessageParams{
		Text: job.Text, ParseMode: job.ParseMode, DisableNotification: job.DisableNotification,
	}
	if params.ParseMode == "" {
		params.Text = limitPlainText(params.Text)
	}
	err := d.Send(ctx, send, job.ChatID, params)
	if job.PlainText == "" || params.ParseMode == "" || !formattingRejected(err) {
		return forbiddenChatError(job.ChatID, err)
	}

	// Native MarkdownV2 and CommonMark can use the same escape characters.
	// Convert a rejected native candidate before falling back to its source.
	if job.Text == job.PlainText && tgFormatRegex.MatchString(job.Text) {
		converted := convertMarkdown(job.PlainText)
		if strings.TrimSpace(converted) != "" && converted != params.Text {
			params.Text = converted
			err = d.Send(ctx, send, job.ChatID, params)
			if !formattingRejected(err) {
				return forbiddenChatError(job.ChatID, err)
			}
		}
	}
	params.Text = limitPlainText(job.PlainText)
	params.ParseMode = ""
	return forbiddenChatError(job.ChatID, d.Send(ctx, send, job.ChatID, params))
}

// SendMigratingPush retries once on a definitive Telegram group migration.
func (d *Delivery) SendMigratingPush(ctx context.Context, send sendMessage, job SendJob, migrate func(context.Context, int64, int64) (int64, error)) error {
	err := d.SendPush(ctx, send, job)
	migration, ok := errors.AsType[*bot.MigrateError](err)
	if !ok {
		return err
	}
	target, err := migrate(ctx, job.ChatID, int64(migration.MigrateToChatID))
	if err != nil {
		return errors.Join(migration, err)
	}
	job.ChatID = target
	return d.SendPush(ctx, send, job)
}

func formattingRejected(err error) bool {
	if !errors.Is(err, bot.ErrorBadRequest) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "can't parse entities") ||
		strings.Contains(msg, "message is too long") ||
		strings.Contains(msg, "message text is empty")
}

func limitPlainText(text string) string {
	var units, last int
	for i, char := range text {
		if units < maxPlainTextUnits {
			last = i
		}
		units += utf16Units(char)
		if units > maxPlainTextUnits {
			return text[:last] + "…"
		}
	}
	return text
}

func utf16Units(ch rune) int {
	if ch > 0xffff {
		return 2
	}
	return 1
}

// SendErrorReason classifies errors without logging message content or API URLs.
func SendErrorReason(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, bot.ErrorForbidden):
		return "forbidden"
	case errors.Is(err, bot.ErrorUnauthorized):
		return "unauthorized"
	case formattingRejected(err):
		return "formatting"
	case errors.Is(err, bot.ErrorBadRequest):
		return "bad_request"
	}
	if _, ok := errors.AsType[*bot.TooManyRequestsError](err); ok {
		return "rate_limited"
	}
	if _, ok := errors.AsType[*bot.MigrateError](err); ok {
		return "chat_migrated"
	}
	return "telegram_api_failure"
}
