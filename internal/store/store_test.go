package store

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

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
	fresh, applied, err := s.RotateToken(ctx, chatID, 100)
	if err != nil || !applied || fresh == token {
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

func TestStoreTokenCacheExpiresWithoutExtendingOnHit(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "cached.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const chatID = 42
	token, err := s.GetOrCreateToken(t.Context(), chatID)
	if err != nil {
		t.Fatal(err)
	}

	var reads int
	if err := s.db.Callback().Query().After("gorm:query").Register("test:count_token_reads", func(*gorm.DB) {
		reads++
	}); err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		resolve := func(wantReads int) {
			t.Helper()
			got, ok, err := s.ResolveChatID(t.Context(), token)
			if err != nil || !ok || got != chatID || reads != wantReads {
				t.Fatalf("resolve: chatID=%d ok=%t err=%v reads=%d, want %d reads", got, ok, err, reads, wantReads)
			}
		}
		resolve(1)
		time.Sleep(tokenCacheTTL - time.Nanosecond)
		resolve(1)
		time.Sleep(time.Nanosecond)
		resolve(2)
		resolve(2)

		unknown := token
		unknown[0] ^= 1
		for wantReads := 3; wantReads <= 4; wantReads++ {
			if _, ok, err := s.ResolveChatID(t.Context(), unknown); err != nil || ok || reads != wantReads {
				t.Fatalf("invalid token: ok=%t err=%v reads=%d, want %d reads", ok, err, reads, wantReads)
			}
		}
	})
}

func TestStoreTokenCacheInvalidatesAcrossConcurrentLookupAndRotation(t *testing.T) {
	s, err := Open(t.Context(), filepath.Join(t.TempDir(), "rotation.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const chatID = 42
	old, err := s.GetOrCreateToken(t.Context(), chatID)
	if err != nil {
		t.Fatal(err)
	}

	queryRead := make(chan struct{})
	resumeQuery := make(chan struct{})
	var queries atomic.Int32
	if err := s.db.Callback().Query().After("gorm:query").Register("test:pause_first_token_read", func(*gorm.DB) {
		if queries.Add(1) == 1 {
			close(queryRead)
			<-resumeQuery
		}
	}); err != nil {
		t.Fatal(err)
	}
	type lookupResult struct {
		chatID int64
		ok     bool
		err    error
	}
	lookup := make(chan lookupResult, 1)
	go func() {
		got, ok, err := s.ResolveChatID(t.Context(), old)
		lookup <- lookupResult{got, ok, err}
	}()
	<-queryRead

	type rotationResult struct {
		token PushToken
		err   error
	}
	rotating := make(chan struct{})
	rotation := make(chan rotationResult, 1)
	go func() {
		close(rotating)
		token, _, err := s.RotateToken(t.Context(), chatID, 100)
		rotation <- rotationResult{token, err}
	}()
	<-rotating
	close(resumeQuery)

	first, changed := <-lookup, <-rotation
	if first.err != nil || !first.ok || first.chatID != chatID || changed.err != nil {
		t.Fatalf("lookup=%+v rotate error=%v", first, changed.err)
	}
	if _, ok, err := s.ResolveChatID(t.Context(), old); err != nil || ok {
		t.Fatalf("old token cached after rotation: ok=%t err=%v", ok, err)
	}
	if got, ok, err := s.ResolveChatID(t.Context(), changed.token); err != nil || !ok || got != chatID {
		t.Fatalf("new token invalid: chatID=%d ok=%t err=%v", got, ok, err)
	}
}

func TestRotateTokenRollsBackReceiptOnWriteFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipt.db")
	ctx := t.Context()
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	old, err := s.GetOrCreateToken(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}

	if err := s.db.Exec(`CREATE TRIGGER fail_rotate BEFORE UPDATE ON push_tokens
		BEGIN SELECT RAISE(ABORT, 'test write failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if _, changed, err := s.RotateToken(ctx, 42, 7); err == nil || changed {
		t.Fatalf("expected rollback, got changed=%t err=%v", changed, err)
	}
	if err := s.db.Exec("DROP TRIGGER fail_rotate").Error; err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ResolveChatID(ctx, old); err != nil || !ok {
		t.Fatalf("failed rotation invalidated the old link: ok=%t err=%v", ok, err)
	}
	fresh, changed, err := s.RotateToken(ctx, 42, 7)
	if err != nil || !changed || fresh == old {
		t.Fatalf("retry should commit after rollback: changed=%t err=%v", changed, err)
	}

	reopened, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if _, changed, err := reopened.RotateToken(ctx, 42, 7); err != nil || changed {
		t.Fatalf("replayed update changed the token after reopen: changed=%t err=%v", changed, err)
	}
	if current, err := reopened.GetOrCreateToken(ctx, 42); err != nil || current != fresh {
		t.Fatalf("replayed update lost the committed token: %v", err)
	}
}

func TestSecureDatabaseFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bot.db")
	files := []string{path, path + "-wal", path + "-shm"}
	for _, name := range files {
		if err := os.WriteFile(name, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := secureDatabaseFiles(path); err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("%s mode = %04o, want 0600", filepath.Base(name), got)
		}
	}
}

func TestOpenSecuresExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.db")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("database mode = %04o, want 0600", got)
	}
}
