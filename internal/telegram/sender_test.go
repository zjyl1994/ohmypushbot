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
			if !sender.Enqueue(SendJob{ChatID: int64(10 + i/sendQueuePerChat)}) {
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
			stats.Failed != sendWorkers || stats.Rejected != 2 || stats.RejectedQueueFull != 1 ||
			stats.RejectedChatLimit != 0 || stats.Queued != 0 || stats.InFlight != 0 {
			t.Fatalf("unexpected shutdown totals: %+v", stats)
		}
	})
}

func TestSenderLimitsWaitingJobsPerChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const hotChat, otherChat = int64(-42), int64(7)
		ready := time.Now().Add(time.Second)
		release := make(chan struct{})
		sender := NewSender(func(ctx context.Context, job SendJob) error {
			if job.ChatID == hotChat {
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}, func(chatID int64) time.Time {
			if chatID == hotChat {
				return ready
			}
			return time.Time{}
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer func() {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_ = sender.Close(ctx)
		}()

		for range sendQueuePerChat {
			if !sender.Enqueue(SendJob{ChatID: hotChat}) {
				t.Fatal("chat queue filled early")
			}
		}
		if sender.Enqueue(SendJob{ChatID: hotChat}) || !sender.Enqueue(SendJob{ChatID: otherChat}) {
			t.Fatal("a full chat queue should reject only that chat")
		}
		synctest.Wait()
		if stats := sender.Stats(); stats.Delivered != 1 || stats.Rejected != 1 || stats.RejectedChatLimit != 1 {
			t.Fatalf("unexpected totals while the hot chat is waiting: %+v", stats)
		}

		time.Sleep(time.Until(ready))
		synctest.Wait()
		if !sender.Enqueue(SendJob{ChatID: hotChat}) {
			t.Fatal("dispatch should free a waiting slot even while the send is in flight")
		}
		close(release)
		if err := sender.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		if stats := sender.Stats(); stats.Delivered != sendQueuePerChat+2 || stats.Queued != 0 {
			t.Fatalf("unexpected totals after draining: %+v", stats)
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

func TestSenderPrioritizesReadyOrdinaryPushesInTheSameChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ready := time.Now().Add(time.Second)
		type delivery struct {
			text      string
			remaining time.Duration
		}
		sent := make(chan delivery, 3)
		sender := NewSender(func(ctx context.Context, job SendJob) error {
			deadline, _ := ctx.Deadline()
			sent <- delivery{job.Text, time.Until(deadline)}
			return nil
		}, func(int64) time.Time { return ready }, slog.New(slog.NewTextHandler(io.Discard, nil)))
		for _, job := range []SendJob{
			{ChatID: 42, Text: "silent", DisableNotification: true},
			{ChatID: 42, Text: "first"}, {ChatID: 42, Text: "second"},
		} {
			if !sender.Enqueue(job) {
				t.Fatal("enqueue failed")
			}
		}
		if err := sender.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		close(sent)
		for _, want := range []delivery{
			{"first", urgentPushLifetime - time.Second}, {"second", urgentPushLifetime - time.Second}, {"silent", deliveryTimeout},
		} {
			if got := <-sent; got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		}
	})
}

func TestSenderReservesWorkerForOrdinaryPushes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		releaseSilent := make(chan struct{})
		sent := make(chan SendJob, 3)
		sender := NewSender(func(ctx context.Context, job SendJob) error {
			sent <- job
			if job.DisableNotification {
				select {
				case <-releaseSilent:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}, func(int64) time.Time { return time.Time{} }, slog.New(slog.NewTextHandler(io.Discard, nil)))
		for _, job := range []SendJob{{ChatID: 1, DisableNotification: true}, {ChatID: 2, DisableNotification: true}} {
			if !sender.Enqueue(job) {
				t.Error("silent enqueue failed")
			}
		}
		synctest.Wait()
		if len(sent) != 1 {
			t.Errorf("got %d in-flight sends, want one silent send", len(sent))
		} else if got := <-sent; got.ChatID != 1 {
			t.Errorf("first silent send: %+v", got)
		}
		if !sender.Enqueue(SendJob{ChatID: 3}) {
			t.Error("ordinary enqueue failed")
		}
		synctest.Wait()
		if len(sent) != 1 {
			t.Errorf("got %d new sends, want one ordinary send", len(sent))
		} else if got := <-sent; got.ChatID != 3 {
			t.Errorf("ordinary send did not bypass blocked silent work: %+v", got)
		}
		close(releaseSilent)
		if err := sender.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		if stats := sender.Stats(); stats.Delivered != 3 {
			t.Fatalf("unexpected delivery totals: %+v", stats)
		}
	})
}

func TestSenderKeepsQueueCapacityForOrdinaryPushes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ready := time.Now().Add(time.Hour)
		sender := NewSender(func(context.Context, SendJob) error { return nil },
			func(int64) time.Time { return ready }, slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer func() {
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			_ = sender.Close(ctx)
		}()
		const silentChatThreshold = sendQueuePerChat - urgentPerChatReserve
		for i := range sendQueueSize - urgentQueueReserve {
			if !sender.Enqueue(SendJob{ChatID: int64(i / silentChatThreshold), DisableNotification: true}) {
				t.Fatalf("silent queue filled at job %d", i)
			}
		}
		if sender.Enqueue(SendJob{ChatID: 0, DisableNotification: true}) ||
			sender.Enqueue(SendJob{ChatID: 999, DisableNotification: true}) {
			t.Fatal("silent push used reserved queue space")
		}
		if !sender.Enqueue(SendJob{ChatID: 0}) || !sender.Enqueue(SendJob{ChatID: 999}) {
			t.Fatal("ordinary push could not use reserved queue space")
		}
		if stats := sender.Stats(); stats.RejectedChatLimit != 1 || stats.RejectedQueueFull != 1 {
			t.Fatalf("unexpected queue totals: %+v", stats)
		}
	})
}

func TestSenderExpiresOrdinaryPushesWhileSilentPushesKeepWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ready := time.Now().Add(time.Minute + time.Second)
		sent := make(chan SendJob, 2)
		sender := NewSender(func(_ context.Context, job SendJob) error {
			sent <- job
			return nil
		}, func(int64) time.Time { return ready }, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if !sender.Enqueue(SendJob{ChatID: 42}) || !sender.Enqueue(SendJob{ChatID: 42, DisableNotification: true}) {
			t.Error("enqueue failed")
		}
		time.Sleep(time.Minute - time.Nanosecond)
		synctest.Wait()
		if stats := sender.Stats(); stats.Expired != 0 || stats.Queued != 2 {
			t.Errorf("ordinary push expired before one minute: %+v", stats)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if stats := sender.Stats(); stats.Expired != 1 || stats.Queued != 1 || len(sent) != 0 {
			t.Errorf("unexpected queue totals at ordinary deadline: %+v", stats)
		}
		if err := sender.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(sent) != 1 || !(<-sent).DisableNotification {
			t.Fatal("only the silent push should have been sent after cooldown")
		}
	})
}
