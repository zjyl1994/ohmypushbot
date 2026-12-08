package app

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestRequestLogsAvoidCredentialData(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var output bytes.Buffer
	log := slog.New(slog.NewTextHandler(&output, nil))
	router := gin.New()
	router.Use(requestLog(log, nil), recoverRequest(log))
	router.POST("/push/:token", func(c *gin.Context) {
		panic(c.Param("token"))
	})

	for _, path := range []string{"/push/test-token?secret=test-query", "/unmatched/test-token"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("test-body"))
		req.Header.Set("X-Telegram-Bot-Api-Secret-Token", "test-header")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if strings.HasPrefix(path, "/push/") && res.Code != http.StatusInternalServerError {
			t.Fatalf("panic response = %d", res.Code)
		}
	}
	logs := output.String()
	if !strings.Contains(logs, "/push/:token") || !strings.Contains(logs, "unmatched") {
		t.Fatal("expected route names in logs")
	}
	if !strings.Contains(logs, "duration=") {
		t.Fatal("expected request duration in logs")
	}
	for _, value := range []string{"test-token", "test-query", "test-header", "test-body"} {
		if strings.Contains(logs, value) {
			t.Fatalf("logged request data: %q", value)
		}
	}
}
