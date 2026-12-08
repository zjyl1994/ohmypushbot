package httpapi

import (
	"errors"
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

// PushLimiterCapacity bounds each per-token rate limiter map on the push
// routes. Invalid, ordinary, and silent pushes each use one limiter.
const PushLimiterCapacity = 10000

func PushHandler(tokens *store.Store, limit *limiter.LRULimiter[store.PushToken], enqueue func(telegram.SendJob) bool) gin.HandlerFunc {
	invalidLimit := limiter.NewLRULimiter[store.PushToken](PushLimiterCapacity)
	silentLimit := limiter.NewLRULimiter[store.PushToken](PushLimiterCapacity)
	return func(c *gin.Context) {
		tokenStr := pushTokenFromRequest(c)
		if tokenStr == "" {
			c.String(http.StatusBadRequest, "missing push token")
			return
		}

		token, err := store.ParsePushToken(tokenStr)
		if err != nil {
			c.String(http.StatusBadRequest, "invalid token format")
			return
		}

		chatID, status, err := tokens.ResolveChatID(c.Request.Context(), token)
		if errors.Is(err, store.ErrTokenLookupBusy) {
			c.String(http.StatusServiceUnavailable, "token validation busy")
			return
		}
		if err != nil {
			c.String(http.StatusBadGateway, "token validation failed")
			return
		}
		query := c.Request.URL.Query()
		silent := query.Has("silent")
		jobLimit := limit
		if silent {
			jobLimit = silentLimit
		}
		switch status {
		case store.TokenMissing:
			if !invalidLimit.Allow(token) {
				c.String(http.StatusTooManyRequests, "rate limit exceeded")
				return
			}
			c.String(http.StatusUnauthorized, "invalid token")
			return
		case store.TokenDisabled:
			if !jobLimit.Allow(token) {
				c.String(http.StatusTooManyRequests, "rate limit exceeded")
				return
			}
			c.String(http.StatusGone, "push link disabled; the recipient must send /start to the bot to restore it")
			return
		}

		if !jobLimit.Allow(token) {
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

		job := telegram.SendJob{ChatID: chatID, DisableNotification: silent}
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

		tokens.RecordTokenUse(token, time.Now())
		c.Status(http.StatusAccepted)
	}
}

// pushTokenFromRequest finds the push credential. The path segment wins over
// the token query parameter, which wins over the Authorization header.
func pushTokenFromRequest(c *gin.Context) string {
	if token := strings.TrimSpace(c.Param("token")); token != "" {
		return token
	}
	if token := strings.TrimSpace(c.Query("token")); token != "" {
		return token
	}
	return bearerToken(c.GetHeader("Authorization"))
}

// bearerToken extracts the credential from an RFC 7235 Bearer challenge.
func bearerToken(header string) string {
	scheme, rest, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "bearer") {
		return ""
	}
	return strings.TrimSpace(rest)
}

func isJSONContentType(header string) bool {
	mediaType, _, err := mime.ParseMediaType(header)
	return err == nil && (mediaType == "application/json" ||
		strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json"))
}

func truncatePushText(text string) string {
	const maxMessageRunes = 3000
	const suffix = "... (truncated)"
	if len(text) <= maxMessageRunes {
		return text
	}
	runes := []rune(text)
	if len(runes) <= maxMessageRunes {
		return text
	}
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
