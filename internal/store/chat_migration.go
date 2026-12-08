package store

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

type chatMigration struct {
	OldChatID int64 `gorm:"primaryKey;autoIncrement:false"`
	NewChatID int64 `gorm:"not null;index"`
}

// RecordChatMigration preserves links when Telegram assigns a new group chat ID.
// If both chats already have links, the old chat ID remains an alias.
func (s *Store) RecordChatMigration(ctx context.Context, from, to int64) (int64, error) {
	if from >= 0 || to >= 0 || from == to {
		return 0, errors.New("invalid Telegram group migration")
	}
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()

	var target int64
	changed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		target, err = canonicalChatID(tx, to)
		if err != nil {
			return err
		}
		if target == from {
			return errors.New("cyclic Telegram group migration")
		}
		existing, err := canonicalChatID(tx, from)
		if err != nil {
			return err
		}
		if existing != from {
			if existing != target {
				return errors.New("conflicting Telegram group migration")
			}
			return nil
		}

		// Keep aliases one hop from the destination, even for chained updates.
		if err := tx.Model(&chatMigration{}).Where("new_chat_id = ?", from).Update("new_chat_id", target).Error; err != nil {
			return err
		}
		if err := tx.Create(&chatMigration{OldChatID: from, NewChatID: target}).Error; err != nil {
			return err
		}
		var record pushToken
		err = tx.Select("chat_id").Take(&record, "chat_id = ?", target).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// Use the existing schema directly when possible, including on rollback.
			err = tx.Model(&pushToken{}).Where("chat_id = ?", from).Update("chat_id", target).Error
		}
		changed = err == nil
		return err
	})
	if err != nil {
		return 0, err
	}
	if changed {
		s.invalidateTokenCache()
	}
	return target, nil
}

func canonicalChatID(db *gorm.DB, chatID int64) (int64, error) {
	if chatID >= 0 {
		return chatID, nil
	}
	var migration chatMigration
	err := db.Take(&migration, "old_chat_id = ?", chatID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return chatID, nil
	}
	return migration.NewChatID, err
}

func migratedChatIDs(db *gorm.DB, chatID int64) *gorm.DB {
	return db.Model(&chatMigration{}).Select("old_chat_id").Where("new_chat_id = ?", chatID)
}
