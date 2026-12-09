package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
	chatID, status, err := s.ResolveChatID(ctx, token)
	if err != nil || status != TokenActive || chatID != -12345 {
		t.Fatalf("resolve existing token: chatID=%d status=%d err=%v", chatID, status, err)
	}
	same, err := s.GetOrCreateToken(ctx, chatID)
	if err != nil || same.String() != original {
		t.Fatalf("start changed existing token: %v", err)
	}
	fresh, applied, err := s.RotateToken(ctx, chatID, 100)
	if err != nil || !applied || fresh == token {
		t.Fatalf("rotate: %v", err)
	}
	if _, status, err := s.ResolveChatID(ctx, token); err != nil || status != TokenMissing {
		t.Fatalf("old token still usable: status=%d err=%v", status, err)
	}
	if got, status, err := s.ResolveChatID(ctx, fresh); err != nil || status != TokenActive || got != chatID {
		t.Fatalf("resolve rotated token: chatID=%d status=%d err=%v", got, status, err)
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
		!migrator.HasColumn(&pushToken{}, "last_used_at") ||
		!migrator.HasIndex(&pushToken{}, "idx_push_tokens_token") {
		t.Fatal("startup migration did not add the column and unique index")
	}
	token, err := s.GetOrCreateToken(t.Context(), 42)
	if err != nil || token.String() != "AAECAwQFBgc" {
		t.Fatalf("startup migration changed an existing token: %v", err)
	}
}

func TestStoreLimitsUncachedTokenLookups(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "lookup.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	cached, err := s.GetOrCreateToken(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}
	uncached, err := s.GetOrCreateToken(ctx, 43)
	if err != nil {
		t.Fatal(err)
	}
	if chatID, status, err := s.ResolveChatID(ctx, cached); err != nil || status != TokenActive || chatID != 42 {
		t.Fatalf("warm lookup: chatID=%d status=%d err=%v", chatID, status, err)
	}

	for range cap(s.lookupSlots) {
		s.lookupSlots <- struct{}{}
	}
	if _, status, err := s.ResolveChatID(ctx, uncached); status != TokenMissing || !errors.Is(err, ErrTokenLookupBusy) {
		t.Fatalf("saturated lookup: status=%d err=%v", status, err)
	}
	if chatID, status, err := s.ResolveChatID(ctx, cached); err != nil || status != TokenActive || chatID != 42 {
		t.Fatalf("cached lookup while saturated: chatID=%d status=%d err=%v", chatID, status, err)
	}
	if stats := s.TokenLookupStats(); stats.SQLiteReads != 1 || stats.Rejected != 1 || stats.CacheHits != 1 {
		t.Fatalf("unexpected lookup totals: %+v", stats)
	}

	<-s.lookupSlots
	if chatID, status, err := s.ResolveChatID(ctx, uncached); err != nil || status != TokenActive || chatID != 43 {
		t.Fatalf("lookup after capacity freed: chatID=%d status=%d err=%v", chatID, status, err)
	}
	if got := len(s.lookupSlots); got != cap(s.lookupSlots)-1 {
		t.Fatalf("lookup slot was not released: %d slots occupied", got)
	}
}

func TestStoreSharesConcurrentTokenLookups(t *testing.T) {
	for _, name := range []string{"known token", "unknown token"} {
		t.Run(name, func(t *testing.T) {
			s, err := Open(t.Context(), filepath.Join(t.TempDir(), "shared.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()

			const chatID = 42
			token, err := s.GetOrCreateToken(t.Context(), chatID)
			if err != nil {
				t.Fatal(err)
			}
			wantStatus := TokenActive
			if name != "known token" {
				token[0] ^= 1
				wantStatus = TokenMissing
			}

			synctest.Test(t, func(t *testing.T) {
				started := make(chan struct{})
				resume := make(chan struct{})
				resumeQuery := sync.OnceFunc(func() { close(resume) })
				defer resumeQuery()
				var first sync.Once
				if err := s.db.Callback().Query().Before("gorm:query").Register("test:pause_shared_lookup", func(*gorm.DB) {
					first.Do(func() { close(started) })
					<-resume
				}); err != nil {
					t.Fatal(err)
				}

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				canceled := make(chan error, 1)
				go func() {
					_, _, err := s.ResolveChatID(ctx, token)
					canceled <- err
				}()
				<-started

				var waiters sync.WaitGroup
				for range maxPendingTokenLookups + 1 {
					waiters.Go(func() {
						got, status, err := s.ResolveChatID(t.Context(), token)
						if err != nil || status != wantStatus || (wantStatus == TokenActive && got != chatID) {
							t.Errorf("shared lookup: chatID=%d status=%d err=%v", got, status, err)
						}
					})
				}
				synctest.Wait()
				cancel()
				synctest.Wait()
				select {
				case err := <-canceled:
					if !errors.Is(err, context.Canceled) {
						t.Errorf("canceled lookup returned %v", err)
					}
				default:
					t.Error("canceled request still waiting for the shared query")
				}
				resumeQuery()
				waiters.Wait()
				if stats := s.TokenLookupStats(); stats.SQLiteReads != 1 || stats.Rejected != 0 {
					t.Fatalf("expected exactly one shared SQLite lookup, got %+v", stats)
				}
			})
		})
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
			got, status, err := s.ResolveChatID(t.Context(), token)
			if err != nil || status != TokenActive || got != chatID || reads != wantReads {
				t.Fatalf("resolve: chatID=%d status=%d err=%v reads=%d, want %d reads", got, status, err, reads, wantReads)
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
			if _, status, err := s.ResolveChatID(t.Context(), unknown); err != nil || status != TokenMissing || reads != wantReads {
				t.Fatalf("invalid token: status=%d err=%v reads=%d, want %d reads", status, err, reads, wantReads)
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
		status TokenStatus
		err    error
	}
	lookup := make(chan lookupResult, 1)
	go func() {
		got, status, err := s.ResolveChatID(t.Context(), old)
		lookup <- lookupResult{got, status, err}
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
	if first.err != nil || first.status != TokenActive || first.chatID != chatID || changed.err != nil {
		t.Fatalf("lookup=%+v rotate error=%v", first, changed.err)
	}
	if _, status, err := s.ResolveChatID(t.Context(), old); err != nil || status != TokenMissing {
		t.Fatalf("old token cached after rotation: status=%d err=%v", status, err)
	}
	if got, status, err := s.ResolveChatID(t.Context(), changed.token); err != nil || status != TokenActive || got != chatID {
		t.Fatalf("new token invalid: chatID=%d status=%d err=%v", got, status, err)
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
	if _, status, err := s.ResolveChatID(ctx, old); err != nil || status != TokenActive {
		t.Fatalf("failed rotation invalidated the old link: status=%d err=%v", status, err)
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

func TestParsePushTokenRejectsMalformedInput(t *testing.T) {
	if _, err := ParsePushToken("not base64!!"); err == nil {
		t.Fatal("expected invalid base64 to fail")
	}
	if _, err := ParsePushToken("AAEC"); err == nil {
		t.Fatal("expected a short token to fail")
	}
	if _, err := ParsePushToken("AAECAwQFBgcJ"); err == nil {
		t.Fatal("expected a long token to fail")
	}
	token, err := ParsePushToken("AAECAwQFBgc")
	if err != nil || token.String() != "AAECAwQFBgc" {
		t.Fatalf("valid token did not roundtrip: %v", err)
	}
}

func TestBuildDSNPreservesExistingQuery(t *testing.T) {
	withQuery := buildDSN("push.db?cache=shared")
	if !strings.Contains(withQuery, "&_pragma=") || !strings.HasPrefix(withQuery, "push.db?cache=shared&") {
		t.Fatalf("unexpected DSN with query: %s", withQuery)
	}
	plain := buildDSN("push.db")
	if !strings.HasPrefix(plain, "push.db?_pragma=") {
		t.Fatalf("unexpected DSN without query: %s", plain)
	}
}

func TestOpenRejectsPathThroughRegularFile(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), filepath.Join(blocker, "nested", "push.db")); err == nil {
		t.Fatal("expected opening a database under a regular file to fail")
	}
}

func TestStartFailsWhenReactivationWriteFails(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "reactivate.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	token, err := s.GetOrCreateToken(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DisableChatTokens(ctx, 42); err != nil {
		t.Fatal(err)
	}

	// /start must surface a failed reactivation instead of answering with a
	// still-disabled link, so Telegram can redeliver the update.
	if err := s.db.Exec(`CREATE TRIGGER fail_reactivate BEFORE UPDATE ON push_tokens
		BEGIN SELECT RAISE(ABORT, 'test write failure'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetOrCreateToken(ctx, 42); err == nil {
		t.Fatal("expected the reactivation write failure to surface")
	}
	if err := s.db.Exec("DROP TRIGGER fail_reactivate").Error; err != nil {
		t.Fatal(err)
	}

	same, err := s.GetOrCreateToken(ctx, 42)
	if err != nil || same != token {
		t.Fatalf("retry did not restore the original link: %v", err)
	}
	if chat, status, err := s.ResolveChatID(ctx, same); err != nil || status != TokenActive || chat != 42 {
		t.Fatalf("restored link not active: chat=%d status=%d err=%v", chat, status, err)
	}
}

func TestStoreDisablesAndRestoresChatTokens(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "disabled.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	kept, err := s.GetOrCreateToken(ctx, 43)
	if err != nil {
		t.Fatal(err)
	}
	token, err := s.GetOrCreateToken(ctx, 42)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DisableChatTokens(ctx, 0); err == nil {
		t.Fatal("expected an invalid chat ID to fail")
	}
	disabled, err := s.DisableChatTokens(ctx, 42)
	if err != nil || disabled != 1 {
		t.Fatalf("disable: rows=%d err=%v", disabled, err)
	}
	if again, err := s.DisableChatTokens(ctx, 42); err != nil || again != 0 {
		t.Fatalf("redundant disable changed rows: rows=%d err=%v", again, err)
	}
	if chat, status, err := s.ResolveChatID(ctx, token); err != nil || status != TokenDisabled || chat != 42 {
		t.Fatalf("disabled link: chat=%d status=%d err=%v", chat, status, err)
	}
	if _, status, err := s.ResolveChatID(ctx, kept); err != nil || status != TokenActive {
		t.Fatalf("unrelated link was disabled: status=%d err=%v", status, err)
	}

	// Rotation issues a fresh link and clears the disabled state.
	rotated, applied, err := s.RotateToken(ctx, 42, 500)
	if err != nil || !applied {
		t.Fatalf("rotate disabled link: %v", err)
	}
	if _, status, err := s.ResolveChatID(ctx, rotated); err != nil || status != TokenActive {
		t.Fatalf("rotated link still disabled: status=%d err=%v", status, err)
	}

	// /start restores a disabled link without changing its token.
	if _, err := s.DisableChatTokens(ctx, 42); err != nil {
		t.Fatal(err)
	}
	restored, err := s.GetOrCreateToken(ctx, 42)
	if err != nil || restored != rotated {
		t.Fatalf("start changed the token: %v", err)
	}
	if _, status, err := s.ResolveChatID(ctx, rotated); err != nil || status != TokenActive {
		t.Fatalf("start did not restore the link: status=%d err=%v", status, err)
	}

	// Migration aliases resolve to the same chat, so disabling the
	// destination also stops links that still store the old chat ID.
	const from, to int64 = -42, -1000000000042
	migrated, err := s.GetOrCreateToken(ctx, from)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordChatMigration(ctx, from, to); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.DisableChatTokens(ctx, to); err != nil || rows != 1 {
		t.Fatalf("disable through migration alias: rows=%d err=%v", rows, err)
	}
	if _, status, err := s.ResolveChatID(ctx, migrated); err != nil || status != TokenDisabled {
		t.Fatalf("alias link not disabled: status=%d err=%v", status, err)
	}
}

func TestFindChatLinkIsReadOnly(t *testing.T) {
	ctx := t.Context()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "find_link.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const chatID int64 = -42
	if _, found, err := s.FindChatLink(ctx, chatID); err != nil || found {
		t.Fatalf("missing link reported found: found=%t err=%v", found, err)
	}

	token, err := s.GetOrCreateToken(ctx, chatID)
	if err != nil {
		t.Fatal(err)
	}
	link, found, err := s.FindChatLink(ctx, chatID)
	if err != nil || !found || link.Token != token || link.Disabled {
		t.Fatalf("active link: found=%t token=%v disabled=%t err=%v", found, link.Token, link.Disabled, err)
	}

	// A disabled link is reported as disabled but stays disabled afterwards.
	if _, err := s.DisableChatTokens(ctx, chatID); err != nil {
		t.Fatal(err)
	}
	link, found, err = s.FindChatLink(ctx, chatID)
	if err != nil || !found || link.Token != token || !link.Disabled {
		t.Fatalf("disabled link: found=%t token=%v disabled=%t err=%v", found, link.Token, link.Disabled, err)
	}
	if _, status, err := s.ResolveChatID(ctx, token); err != nil || status != TokenDisabled {
		t.Fatalf("find changed the link state: status=%d err=%v", status, err)
	}

	// Both sides of a group migration keep resolving to the same link.
	const upgraded int64 = -1000000042
	if _, err := s.RecordChatMigration(ctx, chatID, upgraded); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{chatID, upgraded} {
		link, found, err = s.FindChatLink(ctx, id)
		if err != nil || !found || link.Token != token || !link.Disabled {
			t.Fatalf("find via chat %d: found=%t token=%v disabled=%t err=%v", id, found, link.Token, link.Disabled, err)
		}
	}
}
