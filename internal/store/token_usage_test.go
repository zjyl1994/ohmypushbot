package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/gorm"
)

func TestTokenUsageFlushKeepsLatestTimeAcrossBatches(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const latest = 1_800_000_000
	records := make([]pushToken, tokenUsageBatchSize+1)
	for i := range records {
		records[i].ChatID = int64(i + 1)
		binary.LittleEndian.PutUint64(records[i].Token[:], uint64(i+1))
	}
	if err := s.db.CreateInBatches(&records, tokenUsageBatchSize).Error; err != nil {
		t.Fatal(err)
	}
	for _, row := range records {
		s.RecordTokenUse(row.Token, time.Unix(latest-1, 0))
		s.RecordTokenUse(row.Token, time.Unix(latest, 0))
		s.RecordTokenUse(row.Token, time.Unix(latest-1, 0))
	}
	if written, err := s.FlushTokenUsage(ctx, true); err != nil || written != int64(len(records)) {
		t.Fatalf("wrote %d rows, want %d: %v", written, len(records), err)
	}
	s.RecordTokenUse(records[0].Token, time.Unix(latest-1, 0))
	if written, err := s.FlushTokenUsage(ctx, true); err != nil || written != 0 {
		t.Fatalf("outdated usage updated %d rows: %v", written, err)
	}

	var count int64
	if err := s.db.Model(&pushToken{}).Where("last_used_at = ?", latest).Count(&count).Error; err != nil || count != int64(len(records)) {
		t.Fatalf("found %d current timestamps, want %d: %v", count, len(records), err)
	}
}

func TestTokenUsageRotationDoesNotInheritOldLinkTime(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "rotation.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const chatID = 42
	original, err := s.GetOrCreateToken(ctx, chatID)
	if err != nil {
		t.Fatal(err)
	}
	s.RecordTokenUse(original, time.Unix(1_800_000_000, 0))
	if _, err := s.FlushTokenUsage(ctx, true); err != nil {
		t.Fatal(err)
	}
	s.RecordTokenUse(original, time.Unix(1_800_000_001, 0))
	replacement, changed, err := s.RotateToken(ctx, chatID, 1)
	if err != nil || !changed {
		t.Fatalf("rotate token: changed=%t err=%v", changed, err)
	}
	if _, err := s.FlushTokenUsage(ctx, true); err != nil {
		t.Fatal(err)
	}
	var row pushToken
	if err := s.db.Take(&row, "token = ?", replacement).Error; err != nil || row.LastUsedAt != nil {
		t.Fatalf("new link inherited usage: last_used_at=%v err=%v", row.LastUsedAt, err)
	}
}

func TestTokenUsageBoundsPendingAndCountsFailedEntries(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "capacity.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	stamp := time.Unix(1_800_000_000, 0)
	for i := range tokenUsageCapacity + 1 {
		var token PushToken
		binary.LittleEndian.PutUint64(token[:], uint64(i))
		s.RecordTokenUse(token, stamp)
	}
	s.RecordTokenUse(PushToken{}, stamp.Add(time.Second))
	if got := s.usage.pending[PushToken{}].stamp; got != stamp.Unix()+1 {
		t.Fatalf("existing entry was not updated at capacity: %d", got)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.FlushTokenUsage(ctx, true); err == nil {
		t.Fatal("flush succeeded with canceled context")
	}
	if stats := s.TokenUsageStats(); stats.Dropped != 1 || stats.Failed != tokenUsageCapacity {
		t.Fatalf("unexpected usage stats: %+v", stats)
	}
	if _, err := s.FlushTokenUsage(ctx, true); err != nil {
		t.Fatalf("failed snapshot remained pending: %v", err)
	}
}

func TestTokenUsageRetriesOnlyUncommittedEntries(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "retry.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	records := make([]pushToken, tokenUsageBatchSize+1)
	for i := range records {
		records[i].ChatID = int64(i + 1)
		binary.LittleEndian.PutUint64(records[i].Token[:], uint64(i+1))
	}
	if err := s.db.CreateInBatches(&records, tokenUsageBatchSize).Error; err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1_800_000_000, 0)
	for _, row := range records {
		s.RecordTokenUse(row.Token, stamp)
	}
	var batches int
	if err := s.db.Callback().Raw().Before("gorm:raw").Register("test:timeout_second_batch", func(db *gorm.DB) {
		batches++
		if batches == 2 {
			db.AddError(context.DeadlineExceeded)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if written, err := s.FlushTokenUsage(t.Context(), true); !errors.Is(err, context.DeadlineExceeded) || written != tokenUsageBatchSize {
		t.Fatalf("partial flush wrote %d rows: %v", written, err)
	}
	if stats := s.TokenUsageStats(); stats.Retried != 1 || stats.Failed != 0 {
		t.Fatalf("only the uncommitted entry should be requeued: %+v", stats)
	}
	if written, err := s.FlushTokenUsage(t.Context(), true); err != nil || written != 1 {
		t.Fatalf("retry wrote %d rows: %v", written, err)
	}
}

func TestTokenUsageRetriesEachObservationAtMostOnce(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "retry-limit.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	stamp := time.Unix(1_800_000_000, 0)
	s.RecordTokenUse(PushToken{1}, stamp)
	s.RecordTokenUse(PushToken{2}, stamp)
	expired, cancel := context.WithDeadline(t.Context(), time.Now())
	defer cancel()
	if _, err := s.FlushTokenUsage(expired, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first attempt returned %v", err)
	}
	s.RecordTokenUse(PushToken{2}, stamp.Add(time.Second))
	if _, err := s.FlushTokenUsage(expired, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second attempt returned %v", err)
	}
	if stats := s.TokenUsageStats(); stats.Retried != 3 || stats.Failed != 1 {
		t.Fatalf("only the newer observation should get another attempt: %+v", stats)
	}
	s.RecordTokenUse(PushToken{3}, stamp)
	if _, err := s.FlushTokenUsage(expired, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("final attempt returned %v", err)
	}
	if stats := s.TokenUsageStats(); stats.Retried != 3 || stats.Failed != 3 || len(s.usage.pending) != 0 {
		t.Fatalf("unexpected shutdown totals: %+v", stats)
	}
}

func TestTokenUsageRetriesBusySQLite(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "busy.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	token, err := s.GetOrCreateToken(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.db.Exec("PRAGMA busy_timeout = 0").Error; err != nil {
		t.Fatal(err)
	}

	locker, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Close()
	tx, err := locker.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE push_tokens SET last_used_at = 1 WHERE chat_id = 42"); err != nil {
		t.Fatal(err)
	}

	s.RecordTokenUse(token, time.Unix(1_800_000_000, 0))
	if _, err := s.FlushTokenUsage(ctx, true); err == nil || s.TokenUsageStats().Retried != 1 {
		t.Fatalf("locked database did not queue a retry: %v, stats=%+v", err, s.TokenUsageStats())
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if written, err := s.FlushTokenUsage(ctx, true); err != nil || written != 1 {
		t.Fatalf("retry after lock released wrote %d rows: %v", written, err)
	}
}
