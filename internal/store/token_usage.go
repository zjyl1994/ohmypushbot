package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gosqlite "github.com/glebarez/go-sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	tokenUsageCapacity  = 4096
	tokenUsageBatchSize = 128
)

type tokenUsageBuffer struct {
	mu      sync.Mutex
	pending map[PushToken]tokenUse
	flushMu sync.Mutex
	dropped atomic.Uint64
	failed  atomic.Uint64
	retried atomic.Uint64
}

type tokenUse struct {
	stamp   int64
	retried bool
}

// RecordTokenUse remembers an accepted push without waiting for SQLite.
func (s *Store) RecordTokenUse(token PushToken, usedAt time.Time) {
	usage := &s.usage
	usage.mu.Lock()
	defer usage.mu.Unlock()

	stamp := usedAt.Unix()
	previous, exists := usage.pending[token]
	if exists && previous.stamp >= stamp {
		return
	}
	if !exists && len(usage.pending) >= tokenUsageCapacity {
		usage.dropped.Add(1)
		return
	}
	if usage.pending == nil {
		usage.pending = make(map[PushToken]tokenUse)
	}
	usage.pending[token] = tokenUse{stamp: stamp}
}

// FlushTokenUsage returns the number of rows updated in committed batches.
// When retryTransient is true, uncommitted entries can be requeued once.
func (s *Store) FlushTokenUsage(ctx context.Context, retryTransient bool) (int64, error) {
	usage := &s.usage
	usage.flushMu.Lock()
	defer usage.flushMu.Unlock()

	usage.mu.Lock()
	pending := usage.pending
	usage.pending = nil
	usage.mu.Unlock()
	if len(pending) == 0 {
		return 0, nil
	}

	var written int64
	var keys [tokenUsageBatchSize]PushToken
	args := make([]any, 0, 2*min(len(pending), tokenUsageBatchSize))
	for token, use := range pending {
		keys[len(args)/2] = token
		args = append(args, token, use.stamp)
		batchSize := len(args) / 2
		if batchSize < min(tokenUsageBatchSize, len(pending)) {
			continue
		}

		// A single statement commits each batch atomically. Match the token so
		// a delayed observation cannot update a link issued after rotation.
		values := strings.Repeat("(?, ?),", batchSize-1) + "(?, ?)"
		query := `WITH usage(token, used_at) AS (VALUES ` + values + `)
			UPDATE push_tokens SET last_used_at = usage.used_at
			FROM usage WHERE push_tokens.token = usage.token
			AND (push_tokens.last_used_at IS NULL OR push_tokens.last_used_at < usage.used_at)`
		result := s.db.WithContext(ctx).Exec(query, args...)
		if err := result.Error; err != nil {
			if retryTransient && (errors.Is(ctx.Err(), context.DeadlineExceeded) || transientTokenUsageError(err)) {
				usage.requeue(pending)
			} else {
				usage.failed.Add(uint64(len(pending)))
			}
			return written, fmt.Errorf("flush token usage: %w", err)
		}
		written += result.RowsAffected
		for _, token := range keys[:batchSize] {
			delete(pending, token)
		}
		args = args[:0]
	}
	return written, nil
}

func transientTokenUsageError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if sqliteErr, ok := errors.AsType[*gosqlite.Error](err); ok {
		// The low byte contains the primary SQLite result code.
		code := sqliteErr.Code() & 0xff
		return code == sqlite3.SQLITE_BUSY || code == sqlite3.SQLITE_LOCKED
	}
	return false
}

func (usage *tokenUsageBuffer) requeue(pending map[PushToken]tokenUse) {
	usage.mu.Lock()
	defer usage.mu.Unlock()
	var retried, failed uint64
	for token, use := range pending {
		current, exists := usage.pending[token]
		if exists && current.stamp >= use.stamp {
			continue
		}
		if use.retried || (!exists && len(usage.pending) >= tokenUsageCapacity) {
			failed++
			continue
		}
		if usage.pending == nil {
			usage.pending = make(map[PushToken]tokenUse)
		}
		use.retried = true
		usage.pending[token] = use
		retried++
	}
	usage.retried.Add(retried)
	usage.failed.Add(failed)
}

// TokenUsageStats counts entries lost at capacity, lost on write errors, or queued for retry.
type TokenUsageStats struct {
	Dropped uint64
	Failed  uint64
	Retried uint64
}

func (s *Store) TokenUsageStats() TokenUsageStats {
	return TokenUsageStats{Dropped: s.usage.dropped.Load(), Failed: s.usage.failed.Load(), Retried: s.usage.retried.Load()}
}
