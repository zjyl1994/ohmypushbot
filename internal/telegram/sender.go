package telegram

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/go-telegram/bot/models"
)

const (
	sendWorkers   = 2
	sendQueueSize = 1024
)

type SendJob struct {
	ChatID              int64
	Text                string
	PlainText           string
	ParseMode           models.ParseMode
	DisableNotification bool
}

type Sender struct {
	mu     sync.Mutex
	closed bool
	jobs   chan SendJob
	done   chan struct{}
	cancel context.CancelFunc
}

func NewSender(send func(context.Context, SendJob) error, log *slog.Logger) *Sender {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Sender{
		jobs:   make(chan SendJob, sendQueueSize),
		done:   make(chan struct{}),
		cancel: cancel,
	}
	var workers sync.WaitGroup
	for range sendWorkers {
		workers.Go(func() {
			for job := range s.jobs {
				if ctx.Err() != nil {
					return
				}
				sendCtx, stop := context.WithTimeout(ctx, deliveryTimeout)
				err := send(sendCtx, job)
				stop()
				if err != nil {
					log.Warn("send push message failed", "reason", SendErrorReason(err))
				}
			}
		})
	}
	go func() {
		workers.Wait()
		close(s.done)
	}()
	return s
}

func (s *Sender) Enqueue(job SendJob) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	select {
	case s.jobs <- job:
		return true
	default:
		return false
	}
}

func (s *Sender) Close(ctx context.Context) error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.jobs)
	}
	s.mu.Unlock()

	defer s.cancel()
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%d pushes still queued: %w", len(s.jobs), ctx.Err())
	}
}
