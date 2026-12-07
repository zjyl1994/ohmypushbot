package telegram

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestSenderCloseDrainsQueue(t *testing.T) {
	var sent atomic.Int32
	sender := NewSender(func(context.Context, SendJob) error {
		sent.Add(1)
		return nil
	}, func(int64) time.Time { return time.Time{} }, slog.New(slog.NewTextHandler(io.Discard, nil)))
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
	if stats := sender.Stats(); stats.Accepted != 16 || stats.Delivered != 16 || stats.Failed != 0 || stats.Queued != 0 {
		t.Fatalf("unexpected delivery totals: %+v", stats)
	}
	if sent.Load() != 16 || sender.Enqueue(SendJob{}) {
		t.Fatal("close did not drain the queue and stop intake")
	}
	if err := sender.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSenderRejectsFullQueueAndCancelsInFlightOnShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var started, canceled atomic.Int32
		sender := NewSender(func(ctx context.Context, _ SendJob) error {
			started.Add(1)
			<-ctx.Done()
			if errors.Is(ctx.Err(), context.Canceled) {
				canceled.Add(1)
			}
			return ctx.Err()
		}, func(int64) time.Time { return time.Time{} }, slog.New(slog.NewTextHandler(io.Discard, nil)))

		defer func() {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_ = sender.Close(ctx)
		}()
		for i := range sendWorkers {
			if !sender.Enqueue(SendJob{ChatID: int64(i + 1)}) {
				t.Fatal("enqueue a job for each worker")
			}
		}
		synctest.Wait()
		if got := started.Load(); got != sendWorkers {
			t.Fatalf("got %d active workers, want %d", got, sendWorkers)
		}
		for i := range sendQueueSize {
			if !sender.Enqueue(SendJob{ChatID: 2}) {
				t.Fatalf("queue filled at job %d, want capacity %d", i, sendQueueSize)
			}
		}
		if sender.Enqueue(SendJob{ChatID: 3}) {
			t.Fatal("full queue accepted another job")
		}

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := sender.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, want the shutdown deadline error", err)
		}
		synctest.Wait()
		if started.Load() != sendWorkers || canceled.Load() != sendWorkers {
			t.Fatalf("shutdown started %d jobs and canceled %d, want %d for each", started.Load(), canceled.Load(), sendWorkers)
		}
		if sender.Enqueue(SendJob{ChatID: 4}) {
			t.Fatal("closed queue accepted another job")
		}
		if err := sender.Close(t.Context()); err != nil {
			t.Fatalf("workers did not finish after cancellation: %v", err)
		}
		stats := sender.Stats()
		if stats.Accepted != sendQueueSize+sendWorkers || stats.Dropped != sendQueueSize ||
			stats.Failed != sendWorkers || stats.Rejected != 2 || stats.Queued != 0 || stats.InFlight != 0 {
			t.Fatalf("unexpected shutdown totals: %+v", stats)
		}
	})
}

func TestSenderSkipsWaitingChatAndPreservesItsOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ready := time.Now().Add(3 * time.Second)
		sent := make(chan SendJob, 3)
		sender := NewSender(func(_ context.Context, job SendJob) error {
			sent <- job
			return nil
		}, func(chatID int64) time.Time {
			if chatID == -42 {
				return ready
			}
			return time.Time{}
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))

		for _, job := range []SendJob{
			{ChatID: -42, Text: "first"}, {ChatID: -42, Text: "second"}, {ChatID: 7, Text: "independent"},
		} {
			if !sender.Enqueue(job) {
				t.Fatal("enqueue failed")
			}
		}
		synctest.Wait()
		if len(sent) != 1 || (<-sent).ChatID != 7 {
			t.Fatal("ready chat did not bypass the delayed chat")
		}
		time.Sleep(time.Until(ready))
		synctest.Wait()
		if err := sender.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(sent) != 2 || (<-sent).Text != "first" || (<-sent).Text != "second" {
			t.Fatal("jobs for one chat were reordered")
		}
	})
}
