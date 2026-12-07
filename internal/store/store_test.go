package store

import (
	"path/filepath"
	"sync"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestStoreProductionTokenLifecycle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.db")
	db, err := gorm.Open(sqlite.Open(path))
	if err != nil {
		t.Fatal(err)
	}
	err = db.Exec(`
		CREATE TABLE push_tokens (chat_id INTEGER PRIMARY KEY AUTOINCREMENT, token BLOB, created_at INTEGER);
		CREATE UNIQUE INDEX idx_push_tokens_token ON push_tokens(token);
		INSERT INTO push_tokens VALUES (-12345, X'0001020304050607', 1760000000);
	`).Error
	if err != nil {
		t.Fatalf("create production fixture: %v", err)
	}
	if err := (&Store{db: db}).Close(); err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const original = "AAECAwQFBgc"
	token, err := ParsePushToken(original)
	if err != nil {
		t.Fatal(err)
	}
	chatID, ok, err := s.ResolveChatID(ctx, token)
	if err != nil || !ok || chatID != -12345 {
		t.Fatalf("resolve existing token: chatID=%d ok=%v err=%v", chatID, ok, err)
	}
	same, err := s.GetOrCreateToken(ctx, chatID)
	if err != nil || same.String() != original {
		t.Fatalf("start changed existing token: %v", err)
	}
	fresh, err := s.RotateToken(ctx, chatID)
	if err != nil || fresh == token {
		t.Fatalf("rotate: %v", err)
	}
	if _, ok, err := s.ResolveChatID(ctx, token); err != nil || ok {
		t.Fatalf("old token still usable: ok=%v err=%v", ok, err)
	}
	if got, ok, err := s.ResolveChatID(ctx, fresh); err != nil || !ok || got != chatID {
		t.Fatalf("resolve rotated token: chatID=%d ok=%v err=%v", got, ok, err)
	}

	var storageType, mode string
	if err := s.db.WithContext(ctx).Model(&pushToken{}).Select("typeof(token)").Scan(&storageType).Error; err != nil || storageType != "blob" {
		t.Fatalf("token storage type = %q, err=%v", storageType, err)
	}
	if err := s.db.WithContext(ctx).Raw("PRAGMA journal_mode").Scan(&mode).Error; err != nil || mode != "wal" {
		t.Fatalf("journal mode = %q, err=%v", mode, err)
	}
}

func TestStoreConcurrentFirstUse(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	type result struct {
		token PushToken
		err   error
	}
	var callers sync.WaitGroup
	results := make(chan result, 16)
	for range cap(results) {
		callers.Go(func() {
			token, err := s.GetOrCreateToken(t.Context(), 42)
			results <- result{token, err}
		})
	}
	callers.Wait()
	close(results)

	want := <-results
	if want.err != nil {
		t.Fatal(want.err)
	}
	for got := range results {
		if got.err != nil || got.token != want.token {
			t.Fatalf("concurrent /start returned a different token or failed: %v", got.err)
		}
	}
}

func TestStoreAutoMigratesExistingTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "without-index.db")
	db, err := gorm.Open(sqlite.Open(path))
	if err != nil {
		t.Fatal(err)
	}
	err = db.Exec(`
		CREATE TABLE push_tokens (chat_id INTEGER PRIMARY KEY AUTOINCREMENT, token BLOB);
		INSERT INTO push_tokens VALUES (42, X'0001020304050607');
	`).Error
	closeErr := (&Store{db: db}).Close()
	if err != nil || closeErr != nil {
		t.Fatalf("create migration fixture: %v, %v", err, closeErr)
	}

	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	migrator := s.db.Migrator()
	if !migrator.HasColumn(&pushToken{}, "created_at") ||
		!migrator.HasIndex(&pushToken{}, "idx_push_tokens_token") {
		t.Fatal("startup migration did not add the column and unique index")
	}
	token, err := s.GetOrCreateToken(t.Context(), 42)
	if err != nil || token.String() != "AAECAwQFBgc" {
		t.Fatalf("startup migration changed an existing token: %v", err)
	}
}
