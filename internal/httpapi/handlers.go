package httpapi

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-telegram/bot/models"

	"github.com/zjyl1994/ohmypushbot/internal/limiter"
	"github.com/zjyl1994/ohmypushbot/internal/store"
	"github.com/zjyl1994/ohmypushbot/internal/telegram"
)

func PushHandler(tokens *store.Store, limit *limiter.LRULimiter[store.PushToken], enqueue func(telegram.SendJob) bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		const maxMessageRunes = 3000
		tokenStr := strings.TrimSpace(c.Param("token"))
		if tokenStr == "" {
			c.String(http.StatusBadRequest, "invalid push path")
			return
		}

		token, err := store.ParsePushToken(tokenStr)
		if err != nil {
			c.String(http.StatusBadRequest, "invalid token format")
			return
		}

		if !limit.Allow(token) {
			c.String(http.StatusTooManyRequests, "rate limit exceeded")
			return
		}

		chatID, ok, err := tokens.ResolveChatID(c.Request.Context(), token)
		if err != nil {
			c.String(http.StatusBadGateway, "token validation failed")
			return
		}
		if !ok {
			c.String(http.StatusUnauthorized, "invalid token")
			return
		}

		body, err := io.ReadAll(io.LimitReader(c.Request.Body, 64*1024))
		if err != nil {
			c.String(http.StatusBadRequest, "read body failed")
			return
		}

		text := strings.TrimSpace(string(body))
		if text == "" {
			c.String(http.StatusBadRequest, "empty body")
			return
		}

		runes := []rune(text)
		if len(runes) > maxMessageRunes {
			remaining := len(runes) - maxMessageRunes
			suffix := fmt.Sprintf("... (%d characters remaining)", remaining)
			if len(suffix) >= maxMessageRunes {
				text = string(runes[:maxMessageRunes])
			} else {
				text = string(runes[:maxMessageRunes-len(suffix)]) + suffix
			}
		}

		query := c.Request.URL.Query()
		silent := query.Has("silent")
		var parseMode models.ParseMode
		var plainText string
		if query.Has("mark") {
			formatted := telegram.SmartConvert(text)
			if strings.TrimSpace(formatted) != "" {
				plainText = text
				text = formatted
				parseMode = models.ParseModeMarkdown
			}
		}

		if !enqueue(telegram.SendJob{
			ChatID:              chatID,
			Text:                text,
			PlainText:           plainText,
			ParseMode:           parseMode,
			DisableNotification: silent,
		}) {
			c.String(http.StatusServiceUnavailable, "message queue full")
			return
		}

		c.Status(http.StatusAccepted)
	}
}

func RootRedirectHandler(botUsername string) gin.HandlerFunc {
	target := "https://t.me/" + strings.TrimPrefix(botUsername, "@")
	return func(c *gin.Context) {
		c.Redirect(http.StatusFound, target)
	}
}

func HealthHandler() gin.HandlerFunc {
	return func(c *gin.Context) {
		now := time.Now()
		c.JSON(http.StatusOK, gin.H{
			"server_time": now.Format(time.RFC3339),
			"timestamp":   now.Unix(),
		})
	}
}
