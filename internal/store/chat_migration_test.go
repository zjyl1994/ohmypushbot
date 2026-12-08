package store

import (
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestChatMigrationKeepsBothLinksUntilRevoked(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "migration.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const oldChat, newChat int64 = -42, -1000000000042
	oldToken, err := s.GetOrCreateToken(ctx, oldChat)
	if err != nil {
		t.Fatal(err)
	}
	newToken, err := s.GetOrCreateToken(ctx, newChat)
	if err != nil {
		t.Fatal(err)
	}
	if chat, status, err := s.ResolveChatID(ctx, oldToken); err != nil || status != TokenActive || chat != oldChat {
		t.Fatalf("warm old link: chat=%d status=%d err=%v", chat, status, err)
	}

	for range 2 {
		if chat, err := s.RecordChatMigration(ctx, oldChat, newChat); err != nil || chat != newChat {
			t.Fatalf("record migration: chat=%d err=%v", chat, err)
		}
	}
	for _, token := range []PushToken{oldToken, newToken} {
		if chat, status, err := s.ResolveChatID(ctx, token); err != nil || status != TokenActive || chat != newChat {
			t.Fatalf("migrated link: chat=%d status=%d err=%v", chat, status, err)
		}
	}
	if token, err := s.GetOrCreateToken(ctx, newChat); err != nil || token != newToken {
		t.Fatalf("existing destination link changed: %v", err)
	}
	if _, err := s.RecordChatMigration(ctx, newChat, oldChat); err == nil {
		t.Fatal("accepted a cyclic migration")
	}

	replacement, changed, err := s.RotateToken(ctx, newChat, 789)
	if err != nil || !changed {
		t.Fatalf("revoke migrated links: changed=%t err=%v", changed, err)
	}
	for _, token := range []PushToken{oldToken, newToken} {
		if _, status, err := s.ResolveChatID(ctx, token); err != nil || status != TokenMissing {
			t.Fatalf("revoked migrated link remains valid: status=%d err=%v", status, err)
		}
	}
	if chat, status, err := s.ResolveChatID(ctx, replacement); err != nil || status != TokenActive || chat != newChat {
		t.Fatalf("replacement link: chat=%d status=%d err=%v", chat, status, err)
	}
}

type legacyPushToken struct {
	ChatID    int64     `gorm:"column:chat_id;primaryKey"`
	Token     PushToken `gorm:"column:token;type:blob;size:8;uniqueIndex:idx_push_tokens_token"`
	CreatedAt int64     `gorm:"column:created_at"`
}

func (legacyPushToken) TableName() string { return "push_tokens" }

func TestPreviousSchemaCanReadAndWriteMigratedDatabase(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "previous.db")
	const source, destination int64 = -42, -1000000000042
	original := PushToken{0, 1, 2, 3, 4, 5, 6, 7}
	replacement := PushToken{1, 2, 3, 4, 5, 6, 7, 8}

	legacy, err := gorm.Open(sqlite.Open(path))
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.AutoMigrate(&legacyPushToken{}); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Create(&legacyPushToken{ChatID: source, Token: original}).Error; err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.RecordChatMigration(ctx, source, destination); err != nil {
		t.Fatal(err)
	}
	if token, err := s.GetOrCreateToken(ctx, destination); err != nil || token != original {
		t.Fatalf("destination did not inherit the existing link: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// The previous release migrates only the original push_tokens model and
	// looks up the token directly in that table, without a migration join.
	if err := legacy.AutoMigrate(&legacyPushToken{}); err != nil {
		t.Fatal(err)
	}
	var record legacyPushToken
	if err := legacy.Take(&record, "token = ?", original).Error; err != nil || record.ChatID != destination {
		t.Fatalf("legacy read on upgraded database: chat=%d err=%v", record.ChatID, err)
	}
	if err := legacy.Model(&record).Update("token", replacement).Error; err != nil {
		t.Fatal(err)
	}
	if err := (&Store{db: legacy}).Close(); err != nil {
		t.Fatal(err)
	}

	upgraded, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	if chat, status, err := upgraded.ResolveChatID(ctx, replacement); err != nil || status != TokenActive || chat != destination {
		t.Fatalf("upgrade after legacy write: chat=%d status=%d err=%v", chat, status, err)
	}
	if _, status, err := upgraded.ResolveChatID(ctx, original); err != nil || status != TokenMissing {
		t.Fatalf("legacy write did not revoke old token: status=%d err=%v", status, err)
	}
}
