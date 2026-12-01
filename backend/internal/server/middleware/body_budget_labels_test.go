package middleware

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/gin-gonic/gin"
)

func TestBodyBudgetLabelsExistBeforeAllowlistOrHandlerReads(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, enabled := range []bool{false, true} {
		name := "allowlist_disabled"
		if enabled {
			name = "allowlist_enabled"
		}
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
			defer slog.SetDefault(old)
			budget := httputil.NewBodyMemoryBudget(1)
			key := allowlistAPIKey(enabled, "claude-opus-4.6")
			key.Group.ID = 88
			r := gin.New()
			r.Use(func(c *gin.Context) {
				ctx, release := httputil.WithRequestBodyMemoryBudget(c.Request.Context(), budget)
				defer release()
				c.Request = c.Request.WithContext(ctx)
				c.Set(string(ContextKeyAPIKey), key)
				c.Next()
			})
			r.Use(GroupModelAllowlist())
			r.POST("/v1/messages", func(c *gin.Context) {
				_, _ = httputil.ReadRequestBodyWithPrealloc(c.Request)
			})
			r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-opus-4.6"}`)))
			var record map[string]any
			if err := json.NewDecoder(&logs).Decode(&record); err != nil {
				t.Fatal(err)
			}
			if record["msg"] != "gateway.request_body_budget_exhausted" || record["rejected_group_id"] != float64(88) || record["rejected_route"] != "/v1/messages" {
				t.Fatalf("missing pre-read attribution: %+v", record)
			}
		})
	}
}
