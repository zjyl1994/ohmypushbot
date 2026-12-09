package telegram

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	lru "github.com/hashicorp/golang-lru/v2"
	"golang.org/x/sync/singleflight"
)

const (
	adminCacheTTL  = time.Minute
	adminCacheSize = 4096
)

// adminGate decides whether a message's sender may manage a chat's push link.
// Private chats are self-service; group and channel chats require an
// administrator. One chat's administrator list serves every member's /start
// and /revoke for a short window, so bursts of commands share a single
// Telegram lookup. Failed lookups are not cached, letting callers fail
// closed and the next command retry.
type adminGate struct {
	mu     sync.RWMutex
	chats  *lru.Cache[int64, adminList]
	flight singleflight.Group
	ttl    time.Duration
}

type adminList struct {
	admins    map[int64]struct{}
	fetchedAt time.Time
}

func newAdminGate() *adminGate {
	chats, _ := lru.New[int64, adminList](adminCacheSize)
	return &adminGate{chats: chats, ttl: adminCacheTTL}
}

// isAdmin reports whether the sender of msg may manage the chat's push link.
func (g *adminGate) isAdmin(ctx context.Context, b *bot.Bot, msg *models.Message) (bool, error) {
	if msg.Chat.Type == models.ChatTypePrivate {
		return true, nil
	}
	// Anonymous group administrators send as the chat itself.
	if msg.SenderChat != nil && msg.SenderChat.ID == msg.Chat.ID {
		return true, nil
	}
	if msg.From == nil {
		return false, nil
	}
	return g.chatAdmin(ctx, b, msg.Chat.ID, msg.From.ID)
}

func (g *adminGate) chatAdmin(ctx context.Context, b *bot.Bot, chatID, userID int64) (bool, error) {
	if admins, ok := g.cachedAdmins(chatID, time.Now()); ok {
		_, isAdmin := admins[userID]
		return isAdmin, nil
	}

	result := g.flight.DoChan(strconv.FormatInt(chatID, 10), func() (any, error) {
		// Each waiter can cancel without interrupting the shared query.
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), apiTimeout)
		defer cancel()
		members, err := b.GetChatAdministrators(fetchCtx, &bot.GetChatAdministratorsParams{
			ChatID: chatID,
		})
		if err != nil {
			return nil, err
		}
		admins := adminIDs(members)
		g.mu.Lock()
		g.chats.Add(chatID, adminList{admins: admins, fetchedAt: time.Now()})
		g.mu.Unlock()
		return admins, nil
	})
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case res := <-result:
		if res.Err != nil {
			return false, res.Err
		}
		admins := res.Val.(map[int64]struct{})
		_, isAdmin := admins[userID]
		return isAdmin, nil
	}
}

func (g *adminGate) cachedAdmins(chatID int64, now time.Time) (map[int64]struct{}, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	entry, ok := g.chats.Get(chatID)
	if !ok || now.Sub(entry.fetchedAt) >= g.ttl {
		return nil, false
	}
	return entry.admins, true
}

// adminIDs flattens Telegram's discriminated chat member payloads into the
// set of user IDs that may manage the chat.
func adminIDs(members []models.ChatMember) map[int64]struct{} {
	admins := make(map[int64]struct{}, len(members))
	for _, member := range members {
		switch member.Type {
		case models.ChatMemberTypeOwner:
			if member.Owner != nil && member.Owner.User != nil {
				admins[member.Owner.User.ID] = struct{}{}
			}
		case models.ChatMemberTypeAdministrator:
			if member.Administrator != nil {
				admins[member.Administrator.User.ID] = struct{}{}
			}
		}
	}
	return admins
}
