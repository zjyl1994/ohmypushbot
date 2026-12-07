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

	"github.com/glebarez/sqlite"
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

type Store struct {
	db *gorm.DB
}

type pushToken struct {
	ChatID    int64     `gorm:"column:chat_id;primaryKey"`
	Token     PushToken `gorm:"column:token;type:blob;size:8;uniqueIndex:idx_push_tokens_token"`
	CreatedAt int64     `gorm:"column:created_at"`
}

func (pushToken) TableName() string {
	return "push_tokens"
}

func Open(ctx context.Context, path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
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
	if err := db.WithContext(ctx).AutoMigrate(&pushToken{}); err != nil {
		_ = pool.Close()
		return nil, err
	}
	return &Store{db: db}, nil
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
	pool, err := s.db.DB()
	if err != nil {
		return err
	}
	return pool.Close()
}

func (s *Store) GetOrCreateToken(ctx context.Context, chatID int64) (PushToken, error) {
	token, err := s.tokenForChat(ctx, chatID)
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return token, err
	}

	token, err = s.issueToken(ctx, chatID, false)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		// A concurrent first use already created the token for this chat.
		return s.tokenForChat(ctx, chatID)
	}
	return token, err
}

func (s *Store) tokenForChat(ctx context.Context, chatID int64) (PushToken, error) {
	var record pushToken
	err := s.db.WithContext(ctx).Take(&record, "chat_id = ?", chatID).Error
	return record.Token, err
}

func (s *Store) RotateToken(ctx context.Context, chatID int64) (PushToken, error) {
	return s.issueToken(ctx, chatID, true)
}

func (s *Store) issueToken(ctx context.Context, chatID int64, rotate bool) (PushToken, error) {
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

		result := s.db.WithContext(ctx).Clauses(conflict).Create(&record)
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
	var record pushToken
	err := s.db.WithContext(ctx).Select("chat_id").Take(&record, "token = ?", token).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, false, nil
	}
	return record.ChatID, err == nil, err
}
