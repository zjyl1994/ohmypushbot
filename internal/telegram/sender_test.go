package telegram

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"
)

func TestSenderCloseDrainsQueue(t *testing.T) {
	var sent atomic.Int32
	sender := NewSender(func(context.Context, SendJob) error {
		sent.Add(1)
		return nil
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	for range 16 {
		if !sender.Enqueue(SendJob{ChatID: 1, Text: "hello"}) {
			t.Fatal("enqueue failed")
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := sender.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if sent.Load() != 16 || sender.Enqueue(SendJob{}) {
		t.Fatal("close did not drain the queue and stop intake")
	}
	if err := sender.Close(ctx); err != nil {
		t.Fatal(err)
	}
}
