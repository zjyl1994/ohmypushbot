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
	sendWorkers          = 2
	sendQueueSize        = 1024
	sendQueuePerChat     = 32
	urgentQueueReserve   = 128
	urgentPerChatReserve = 8
	urgentPushLifetime   = time.Minute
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
	mu           sync.Mutex
	closed       bool
	urgent       []queuedPush
	silent       []queuedPush
	queuedByChat map[int64]int
	inFlight     map[int64]bool
	changed      chan struct{}
	readyAt      func(int64) time.Time
	done         chan struct{}
	cancel       context.CancelFunc
	outcomes     SenderStats
}

func NewSender(send func(context.Context, SendJob) error, readyAt func(int64) time.Time, log *slog.Logger) *Sender {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Sender{
		queuedByChat: make(map[int64]int),
		inFlight:     make(map[int64]bool),
		changed:      make(chan struct{}),
		readyAt:      readyAt,
		done:         make(chan struct{}),
		cancel:       cancel,
	}
	var workers sync.WaitGroup
	for worker := range sendWorkers {
		// Reserve one worker for urgent pushes even during a slow silent send.
		allowSilent := worker != 0
		workers.Go(func() {
			for {
				push, ok := s.next(ctx, allowSilent)
				if !ok {
					return
				}
				wait := time.Since(push.queuedAt)
				if wait >= time.Second {
					log.Info("push waited in queue", "duration", wait)
				}
				deadline := push.queuedAt.Add(urgentPushLifetime)
				if push.job.DisableNotification {
					deadline = time.Now().Add(deliveryTimeout)
				}
				sendCtx, stop := context.WithDeadline(ctx, deadline)
				err := sendCtx.Err()
				if err == nil {
					err = send(sendCtx, push.job)
				}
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
	now := time.Now()
	s.expireUrgent(now)
	queueLimit, chatLimit := sendQueueSize, sendQueuePerChat
	if job.DisableNotification {
		queueLimit -= urgentQueueReserve
		chatLimit -= urgentPerChatReserve
	}
	switch {
	case s.closed:
		s.outcomes.Rejected++
		return false
	case s.queuedByChat[job.ChatID] >= chatLimit:
		s.outcomes.Rejected++
		s.outcomes.RejectedChatLimit++
		return false
	case len(s.urgent)+len(s.silent) >= queueLimit:
		s.outcomes.Rejected++
		s.outcomes.RejectedQueueFull++
		return false
	}
	push := queuedPush{job: job, queuedAt: now}
	if job.DisableNotification {
		s.silent = append(s.silent, push)
	} else {
		s.urgent = append(s.urgent, push)
	}
	s.queuedByChat[job.ChatID]++
	s.outcomes.Accepted++
	s.notify()
	return true
}

func (s *Sender) next(ctx context.Context, allowSilent bool) (queuedPush, bool) {
	for {
		s.mu.Lock()
		if ctx.Err() != nil {
			s.mu.Unlock()
			return queuedPush{}, false
		}
		now := time.Now()
		s.expireUrgent(now)
		if s.closed && len(s.urgent) == 0 && (!allowSilent || len(s.silent) == 0) {
			s.mu.Unlock()
			return queuedPush{}, false
		}
		var earliest time.Time
		if len(s.urgent) != 0 {
			earliest = s.urgent[0].queuedAt.Add(urgentPushLifetime)
		}
		deferred := make(map[int64]bool)
		push, ok := s.takeReady(&s.urgent, now, deferred, &earliest)
		if !ok && allowSilent {
			push, ok = s.takeReady(&s.silent, now, deferred, &earliest)
		}
		if ok {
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

// takeReady is called with s.mu held. Both priorities share the per-chat send slot.
func (s *Sender) takeReady(queue *[]queuedPush, now time.Time, deferred map[int64]bool, earliest *time.Time) (queuedPush, bool) {
	for i, push := range *queue {
		chatID := push.job.ChatID
		if s.inFlight[chatID] || deferred[chatID] {
			continue
		}
		if ready := s.readyAt(chatID); ready.After(now) {
			deferred[chatID] = true
			if earliest.IsZero() || ready.Before(*earliest) {
				*earliest = ready
			}
			continue
		}
		*queue = slices.Delete(*queue, i, i+1)
		s.removeWaiting(chatID)
		s.inFlight[chatID] = true
		return push, true
	}
	return queuedPush{}, false
}

// expireUrgent is called with s.mu held. The urgent queue is ordered by admission time.
func (s *Sender) expireUrgent(now time.Time) {
	expired := 0
	for _, push := range s.urgent {
		if now.Before(push.queuedAt.Add(urgentPushLifetime)) {
			break
		}
		s.removeWaiting(push.job.ChatID)
		expired++
	}
	if expired > 0 {
		s.urgent = slices.Delete(s.urgent, 0, expired)
		s.outcomes.Expired += uint64(expired)
	}
}

func (s *Sender) removeWaiting(chatID int64) {
	if count := s.queuedByChat[chatID] - 1; count == 0 {
		delete(s.queuedByChat, chatID)
	} else {
		s.queuedByChat[chatID] = count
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
	Expired                                        uint64
	RejectedChatLimit, RejectedQueueFull           uint64
	Queued, InFlight                               int
	OldestQueueAge                                 time.Duration
}

func (s *Sender) Stats() SenderStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	stats := s.outcomes
	stats.Queued = len(s.urgent) + len(s.silent)
	stats.InFlight = len(s.inFlight)
	if len(s.urgent) != 0 {
		stats.OldestQueueAge = time.Since(s.urgent[0].queuedAt)
	}
	if len(s.silent) != 0 {
		stats.OldestQueueAge = max(stats.OldestQueueAge, time.Since(s.silent[0].queuedAt))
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
		queued, inFlight := len(s.urgent)+len(s.silent), len(s.inFlight)
		s.outcomes.Dropped += uint64(queued)
		s.urgent, s.silent = nil, nil
		s.queuedByChat = nil
		return fmt.Errorf("%d queued pushes dropped, cancellation requested for %d in-flight sends: %w", queued, inFlight, ctx.Err())
	}
}
