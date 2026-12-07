package store

import (
	"context"
	"crypto/rand"
	"database/sql/driver"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/glebarez/sqlite"
	lru "github.com/hashicorp/golang-lru/v2"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

type PushToken [8]byte

func (t PushToken) String() string {
	return base64.RawURLEncoding.EncodeToString(t[:])
}

func (t PushToken) Value() (driver.Value, error) {
	return t[:], nil
}

func (t *PushToken) Scan(value any) error {
	var raw []byte
	switch value := value.(type) {
	case []byte:
		raw = value
	case string:
		raw = []byte(value)
	default:
		return fmt.Errorf("invalid stored token type: %T", value)
	}
	if len(raw) != len(t) {
		return fmt.Errorf("invalid stored token length: %d", len(raw))
	}
	copy(t[:], raw)
	return nil
}

func ParsePushToken(value string) (PushToken, error) {
	var token PushToken
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return token, err
	}
	if len(raw) != len(token) {
		return token, errors.New("invalid token length")
	}
	copy(token[:], raw)
	return token, nil
}

const (
	tokenCacheTTL  = 5 * time.Second
	tokenCacheSize = 4096
	// Keep receipts beyond Telegram's 24-hour update retention window.
	rotationReceiptTTL = 48 * time.Hour
)

type tokenCacheEntry struct {
	chatID    int64
	expiresAt time.Time
}

type Store struct {
	db *gorm.DB

	// Prevent a lookup from caching a token after it has been revoked.
	tokenMu       sync.RWMutex
	tokenCache    *lru.Cache[PushToken, tokenCacheEntry]
	cacheHits     atomic.Uint64
	lookupReads   atomic.Uint64
	unknownTokens atomic.Uint64
}

type pushToken struct {
	ChatID    int64     `gorm:"column:chat_id;primaryKey"`
	Token     PushToken `gorm:"column:token;type:blob;size:8;uniqueIndex:idx_push_tokens_token"`
	CreatedAt int64     `gorm:"column:created_at"`
}

type rotationReceipt struct {
	UpdateID  int64 `gorm:"primaryKey;autoIncrement:false"`
	CreatedAt int64 `gorm:"index"`
}

func (pushToken) TableName() string {
	return "push_tokens"
}

func Open(ctx context.Context, path string) (*Store, error) {
	dbPath, _, _ := strings.Cut(path, "?")
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return nil, err
	}
	db, err := gorm.Open(sqlite.Open(buildDSN(path)), &gorm.Config{
		// Query traces can include push credentials and chat IDs.
		Logger:         logger.Default.LogMode(logger.Silent),
		TranslateError: true,
	})
	if err != nil {
		return nil, err
	}
	pool, err := db.DB()
	if err != nil {
		return nil, err
	}
	pool.SetMaxOpenConns(1)
	if err := db.WithContext(ctx).AutoMigrate(&pushToken{}, &rotationReceipt{}, &chatMigration{}); err != nil {
		_ = pool.Close()
		return nil, err
	}
	if err := secureDatabaseFiles(dbPath); err != nil {
		_ = pool.Close()
		return nil, err
	}
	cache, _ := lru.New[PushToken, tokenCacheEntry](tokenCacheSize)
	return &Store{db: db, tokenCache: cache}, nil
}

// secureDatabaseFiles makes the database and its WAL/SHM sidecars private.
// They contain push credentials and chat IDs even when the parent directory
// was created by someone else with looser permissions.
func secureDatabaseFiles(dbPath string) error {
	var errs []error
	for _, name := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := os.Chmod(name, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func buildDSN(path string) string {
	pragmas := url.Values{"_pragma": {"journal_mode(WAL)", "synchronous(NORMAL)", "busy_timeout(5000)"}}
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator + pragmas.Encode()
}

func (s *Store) Close() error {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	if s.tokenCache != nil {
		s.tokenCache.Purge()
	}

	pool, err := s.db.DB()
	if err != nil {
		return err
	}
	return pool.Close()
}

func (s *Store) GetOrCreateToken(ctx context.Context, chatID int64) (PushToken, error) {
	s.tokenMu.RLock()
	defer s.tokenMu.RUnlock()
	db := s.db.WithContext(ctx)
	chatID, err := canonicalChatID(db, chatID)
	if err != nil {
		return PushToken{}, err
	}
	token, err := tokenForChat(db, chatID)
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return token, err
	}

	token, err = issueToken(db, chatID, false)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// A concurrent first use already created the token for this chat.
		return tokenForChat(db, chatID)
	}
	return token, err
}

func tokenForChat(db *gorm.DB, chatID int64) (PushToken, error) {
	var record pushToken
	err := db.Take(&record, "chat_id = ?", chatID).Error
	if chatID < 0 && errors.Is(err, gorm.ErrRecordNotFound) {
		err = db.Where("chat_id IN (?)", migratedChatIDs(db, chatID)).Order("chat_id").Take(&record).Error
	}
	return record.Token, err
}

// RotateToken processes a Telegram update once, even if it is delivered again.
func (s *Store) RotateToken(ctx context.Context, chatID int64, updateID int64) (PushToken, bool, error) {
	if updateID <= 0 {
		return PushToken{}, false, errors.New("invalid rotation update ID")
	}
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()

	var token PushToken
	changed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now()
		if err := tx.Where("created_at < ?", now.Add(-rotationReceiptTTL).Unix()).Delete(&rotationReceipt{}).Error; err != nil {
			return err
		}
		receipt := rotationReceipt{UpdateID: updateID, CreatedAt: now.Unix()}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&receipt)
		if result.Error != nil || result.RowsAffected == 0 {
			return result.Error
		}
		target, err := canonicalChatID(tx, chatID)
		if err != nil {
			return err
		}
		if target < 0 {
			if err := tx.Where("chat_id IN (?)", migratedChatIDs(tx, target)).Delete(&pushToken{}).Error; err != nil {
				return err
			}
		}
		token, err = issueToken(tx, target, true)
		changed = err == nil
		return err
	})
	if err != nil {
		return PushToken{}, false, err
	}
	if changed {
		s.tokenCache.Purge()
	}
	return token, changed, nil
}

func issueToken(db *gorm.DB, chatID int64, rotate bool) (PushToken, error) {
	conflict := clause.OnConflict{Columns: []clause.Column{{Name: "chat_id"}}, DoNothing: !rotate}
	if rotate {
		conflict.DoUpdates = clause.AssignmentColumns([]string{"token", "created_at"})
		conflict.Where = clause.Where{Exprs: []clause.Expression{
			clause.Neq{
				Column: clause.Column{Table: clause.CurrentTable, Name: "token"},
				Value:  clause.Column{Table: "excluded", Name: "token"},
			},
		}}
	}
	for range 10 {
		record := pushToken{ChatID: chatID}
		if _, err := rand.Read(record.Token[:]); err != nil {
			return PushToken{}, err
		}

		result := db.Clauses(conflict).Create(&record)
		if errors.Is(result.Error, gorm.ErrDuplicatedKey) {
			continue
		}
		if result.Error != nil {
			return PushToken{}, result.Error
		}
		if result.RowsAffected != 0 {
			return record.Token, nil
		}
		if !rotate {
			return PushToken{}, gorm.ErrRecordNotFound
		}
	}
	return PushToken{}, errors.New("token collision")
}

func (s *Store) ResolveChatID(ctx context.Context, token PushToken) (int64, bool, error) {
	s.tokenMu.RLock()
	defer s.tokenMu.RUnlock()
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}

	now := time.Now()
	if entry, ok := s.tokenCache.Get(token); ok && now.Before(entry.expiresAt) {
		s.cacheHits.Add(1)
		return entry.chatID, true, nil
	}

	s.lookupReads.Add(1)
	var record pushToken
	err := s.db.WithContext(ctx).
		Select("COALESCE(chat_migrations.new_chat_id, push_tokens.chat_id) AS chat_id").
		Joins("LEFT JOIN chat_migrations ON chat_migrations.old_chat_id = push_tokens.chat_id").
		Take(&record, "push_tokens.token = ?", token).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		s.unknownTokens.Add(1)
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	s.tokenCache.Add(token, tokenCacheEntry{chatID: record.ChatID, expiresAt: now.Add(tokenCacheTTL)})
	return record.ChatID, true, nil
}

type TokenLookupStats struct {
	CacheHits     uint64
	SQLiteReads   uint64
	UnknownTokens uint64
}

func (s *Store) TokenLookupStats() TokenLookupStats {
	return TokenLookupStats{
		CacheHits: s.cacheHits.Load(), SQLiteReads: s.lookupReads.Load(), UnknownTokens: s.unknownTokens.Load(),
	}
}
