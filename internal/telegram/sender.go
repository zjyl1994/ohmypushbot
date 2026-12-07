package telegram

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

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

type queuedPush struct {
	job      SendJob
	queuedAt time.Time
}

type Sender struct {
	mu       sync.Mutex
	closed   bool
	jobs     []queuedPush
	inFlight map[int64]bool
	changed  chan struct{}
	readyAt  func(int64) time.Time
	done     chan struct{}
	cancel   context.CancelFunc
	outcomes SenderStats
}

func NewSender(send func(context.Context, SendJob) error, readyAt func(int64) time.Time, log *slog.Logger) *Sender {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Sender{
		inFlight: make(map[int64]bool),
		changed:  make(chan struct{}),
		readyAt:  readyAt,
		done:     make(chan struct{}),
		cancel:   cancel,
	}
	var workers sync.WaitGroup
	for range sendWorkers {
		workers.Go(func() {
			for {
				push, ok := s.next(ctx)
				if !ok {
					return
				}
				wait := time.Since(push.queuedAt)
				if wait >= time.Second {
					log.Info("push waited in queue", "duration", wait)
				}
				sendCtx, stop := context.WithTimeout(ctx, deliveryTimeout)
				err := send(sendCtx, push.job)
				stop()
				if err != nil {
					log.Warn("send push message failed", "reason", SendErrorReason(err), "queue_wait", wait)
				}
				s.finished(push.job.ChatID, err)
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
	if s.closed || len(s.jobs) >= sendQueueSize {
		s.outcomes.Rejected++
		return false
	}
	s.jobs = append(s.jobs, queuedPush{job: job, queuedAt: time.Now()})
	s.outcomes.Accepted++
	s.notify()
	return true
}

func (s *Sender) next(ctx context.Context) (queuedPush, bool) {
	for {
		s.mu.Lock()
		if ctx.Err() != nil || (s.closed && len(s.jobs) == 0) {
			s.mu.Unlock()
			return queuedPush{}, false
		}
		now := time.Now()
		var earliest time.Time
		deferred := make(map[int64]bool)
		for i, push := range s.jobs {
			chatID := push.job.ChatID
			if s.inFlight[chatID] || deferred[chatID] {
				continue
			}
			ready := s.readyAt(chatID)
			if ready.After(now) {
				deferred[chatID] = true
				if earliest.IsZero() || ready.Before(earliest) {
					earliest = ready
				}
				continue
			}
			s.jobs = slices.Delete(s.jobs, i, i+1)
			s.inFlight[chatID] = true
			s.mu.Unlock()
			return push, true
		}
		changed := s.changed
		s.mu.Unlock()

		var timer *time.Timer
		var ready <-chan time.Time
		if !earliest.IsZero() {
			timer = time.NewTimer(time.Until(earliest))
			ready = timer.C
		}
		select {
		case <-changed:
		case <-ready:
		case <-ctx.Done():
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (s *Sender) finished(chatID int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.inFlight, chatID)
	if err == nil {
		s.outcomes.Delivered++
	} else {
		s.outcomes.Failed++
	}
	s.notify()
}

// notify broadcasts a change while s.mu is held.
func (s *Sender) notify() {
	close(s.changed)
	s.changed = make(chan struct{})
}

type SenderStats struct {
	Accepted, Delivered, Failed, Rejected, Dropped uint64
	Queued, InFlight                               int
	OldestQueueAge                                 time.Duration
}

func (s *Sender) Stats() SenderStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	stats := s.outcomes
	stats.Queued = len(s.jobs)
	stats.InFlight = len(s.inFlight)
	if stats.Queued != 0 {
		stats.OldestQueueAge = time.Since(s.jobs[0].queuedAt)
	}
	return stats
}

func (s *Sender) Close(ctx context.Context) error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		s.notify()
	}
	s.mu.Unlock()

	defer s.cancel()
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		defer s.mu.Unlock()
		s.cancel()
		queued, inFlight := len(s.jobs), len(s.inFlight)
		s.outcomes.Dropped += uint64(queued)
		s.jobs = nil
		return fmt.Errorf("%d queued pushes dropped, cancellation requested for %d in-flight sends: %w", queued, inFlight, ctx.Err())
	}
}
