package httpapi

import (
	"fmt"
	"io"
	"mime"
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
	invalidLimit := limiter.NewLRULimiter[store.PushToken](10000)
	return func(c *gin.Context) {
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

		chatID, ok, err := tokens.ResolveChatID(c.Request.Context(), token)
		if err != nil {
			c.String(http.StatusBadGateway, "token validation failed")
			return
		}
		if !ok {
			if !invalidLimit.Allow(token) {
				c.String(http.StatusTooManyRequests, "rate limit exceeded")
				return
			}
			c.String(http.StatusUnauthorized, "invalid token")
			return
		}

		if !limit.Allow(token) {
			c.String(http.StatusTooManyRequests, "rate limit exceeded")
			return
		}

		const maxBodyBytes = 64 * 1024
		jsonRequest := isJSONContentType(c.GetHeader("Content-Type"))
		readLimit := int64(maxBodyBytes)
		if jsonRequest {
			readLimit++
		}
		body, err := io.ReadAll(io.LimitReader(c.Request.Body, readLimit))
		if err != nil {
			c.String(http.StatusBadRequest, "read body failed")
			return
		}
		if len(body) > maxBodyBytes {
			body = body[:maxBodyBytes]
			jsonRequest = false
		}

		text := strings.TrimSpace(string(body))
		if text == "" {
			c.String(http.StatusBadRequest, "empty body")
			return
		}

		query := c.Request.URL.Query()
		job := telegram.SendJob{ChatID: chatID, DisableNotification: query.Has("silent")}
		if jsonRequest {
			if plain, formatted, ok := telegram.FormatJSON(body); ok {
				job.Text = formatted
				job.PlainText = plain
				job.ParseMode = models.ParseModeMarkdown
			}
		}
		if job.Text == "" {
			job.Text = truncatePushText(text)
			if query.Has("mark") {
				formatted := telegram.SmartConvert(job.Text)
				if strings.TrimSpace(formatted) != "" {
					job.PlainText = job.Text
					job.Text = formatted
					job.ParseMode = models.ParseModeMarkdown
				}
			}
		}

		if !enqueue(job) {
			c.String(http.StatusServiceUnavailable, "message queue full")
			return
		}

		c.Status(http.StatusAccepted)
	}
}

func isJSONContentType(header string) bool {
	mediaType, _, err := mime.ParseMediaType(header)
	return err == nil && (mediaType == "application/json" ||
		strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json"))
}

func truncatePushText(text string) string {
	const maxMessageRunes = 3000
	runes := []rune(text)
	if len(runes) <= maxMessageRunes {
		return text
	}
	remaining := len(runes) - maxMessageRunes
	suffix := fmt.Sprintf("... (%d characters remaining)", remaining)
	return string(runes[:maxMessageRunes-len(suffix)]) + suffix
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
