package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestClaudeMessagesJSONKeepalive_HandlerFallbackStaysJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	stop := service.StartClaudeMessagesJSONKeepalive(c, time.Millisecond)
	defer stop()
	require.Eventually(t, func() bool { return c.Writer.Status() == http.StatusOK && !c.Writer.Written() && c.Writer.Size() == -1 }, time.Second, time.Millisecond)
	// Wait until a physical heartbeat is flushed, without racing the recorder.
	time.Sleep(10 * time.Millisecond)
	require.True(t, service.StopClaudeMessagesJSONKeepaliveCommitted(c), "exercise fallback after a physical heartbeat")
	before := c.Writer.Size()
	require.Equal(t, -1, before)
	h := &GatewayHandler{}
	require.True(t, h.ensureForwardErrorResponse(c, false))
	require.True(t, json.Valid(rec.Body.Bytes()), rec.Body.String())
	require.Equal(t, "Upstream request failed", gjson.Get(rec.Body.String(), "error.message").String())
	require.False(t, strings.Contains(rec.Body.String(), "data:"))
	require.True(t, gatewayForwardErrorAlreadyCommunicated(c, before, assertionError{}))
}

type assertionError struct{}

func (assertionError) Error() string { return "test forward error" }

func TestClaudeMessagesJSONKeepalive_HandlerConfiguration(t *testing.T) {
	h := &GatewayHandler{}
	require.Zero(t, h.claudeMessagesJSONKeepaliveInterval())
	h.cfg = &config.Config{}
	require.Zero(t, h.claudeMessagesJSONKeepaliveInterval())
	h.cfg.Gateway.ClaudeNonstreamKeepaliveInterval = 15
	require.Equal(t, 15*time.Second, h.claudeMessagesJSONKeepaliveInterval())
	openAI := &OpenAIGatewayHandler{cfg: h.cfg}
	require.Equal(t, 15*time.Second, openAI.claudeMessagesJSONKeepaliveInterval())
}

func TestClaudeMessagesJSONKeepalive_PanicRecoveryRemainsJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	h := &OpenAIGatewayHandler{}
	func() {
		streamStarted := false
		defer h.recoverAnthropicMessagesPanic(c, &streamStarted)
		stop := service.StartClaudeMessagesJSONKeepalive(c, time.Millisecond)
		defer stop()
		time.Sleep(15 * time.Millisecond)
		require.True(t, service.StopClaudeMessagesJSONKeepaliveCommitted(c))
		panic("synthetic request panic")
	}()
	require.True(t, json.Valid(rec.Body.Bytes()), rec.Body.String())
	require.Equal(t, "error", gjson.Get(rec.Body.String(), "type").String())
	require.NotContains(t, rec.Body.String(), "data:")
}
