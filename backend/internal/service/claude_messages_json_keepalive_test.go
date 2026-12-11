package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func claudeJSONKeepaliveContext() (*gin.Context, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	return c, rec
}

func waitClaudeJSONHeartbeat(t *testing.T, c *gin.Context) {
	t.Helper()
	k := claudeMessagesJSONKeepaliveFromContext(c)
	require.NotNil(t, k)
	require.Eventually(t, func() bool { k.mu.Lock(); defer k.mu.Unlock(); return k.bytes > 0 }, time.Second, time.Millisecond)
}

func TestClaudeMessagesJSONKeepalive_CompleteJSONAndLogicalWrites(t *testing.T) {
	c, rec := claudeJSONKeepaliveContext()
	original := c.Writer
	stop := StartClaudeMessagesJSONKeepalive(c, 2*time.Millisecond)
	waitClaudeJSONHeartbeat(t, c)
	require.Equal(t, -1, c.Writer.Size(), "heartbeats must not prevent account failover")
	require.False(t, c.Writer.Written(), "only business output counts as committed")
	c.JSON(http.StatusOK, gin.H{"id": "msg_test", "type": "message", "usage": gin.H{"input_tokens": 12, "output_tokens": 7}})
	require.True(t, c.Writer.Written())
	require.Greater(t, c.Writer.Size(), 0)
	stop()
	require.NotSame(t, original, c.Writer, "logical writer survives outer recovery")
	require.True(t, rec.Flushed)
	require.True(t, strings.HasPrefix(rec.Body.String(), " \n"))
	require.True(t, json.Valid(rec.Body.Bytes()))
	require.Equal(t, int64(12), gjson.Get(rec.Body.String(), "usage.input_tokens").Int())
	require.Equal(t, "identity", rec.Header().Get("Content-Encoding"))
	require.Contains(t, rec.Header().Get("Cache-Control"), "no-transform")
	require.NotContains(t, rec.Body.String(), "data:")
}

func TestClaudeMessagesJSONKeepalive_LateErrorIsJSONAndRecorded(t *testing.T) {
	c, rec := claudeJSONKeepaliveContext()
	stop := StartClaudeMessagesJSONKeepalive(c, time.Millisecond)
	defer stop()
	waitClaudeJSONHeartbeat(t, c)
	writeGatewayErrorResponse(c, http.StatusBadGateway, "upstream_error", "provider failed")
	require.Equal(t, http.StatusOK, rec.Code, "first heartbeat already committed HTTP status")
	require.True(t, json.Valid(rec.Body.Bytes()), rec.Body.String())
	require.Equal(t, "provider failed", gjson.Get(rec.Body.String(), "error.message").String())
	require.NotContains(t, rec.Body.String(), "data:")
	entry, ok := GetOpsStreamError(c)
	require.True(t, ok)
	require.True(t, entry.NonStream)
	require.True(t, entry.CountTowardsSLA)
	require.Equal(t, http.StatusBadGateway, entry.IntendedStatus)
}

func TestClaudeMessagesJSONKeepalive_FastErrorKeepsStatus(t *testing.T) {
	c, rec := claudeJSONKeepaliveContext()
	stop := StartClaudeMessagesJSONKeepalive(c, time.Hour)
	defer stop()
	c.JSON(http.StatusTooManyRequests, gin.H{"type": "error", "error": gin.H{"type": "rate_limit_error", "message": "full"}})
	require.Equal(t, http.StatusTooManyRequests, rec.Code)
	require.False(t, rec.Flushed)
	_, ok := GetOpsStreamError(c)
	require.False(t, ok)
}

func TestClaudeMessagesJSONKeepalive_DisabledAndStopped(t *testing.T) {
	c, rec := claudeJSONKeepaliveContext()
	original := c.Writer
	StartClaudeMessagesJSONKeepalive(c, 0)()
	require.Same(t, original, c.Writer)
	require.Empty(t, rec.Header().Get("Content-Encoding"))
	stop := StartClaudeMessagesJSONKeepalive(c, time.Hour)
	stop()
	stop()
	require.NotSame(t, original, c.Writer)
	require.Empty(t, rec.Body.String())
}

func TestClaudeMessagesJSONKeepalive_HeaderMutationStopsHeartbeats(t *testing.T) {
	c, rec := claudeJSONKeepaliveContext()
	stop := StartClaudeMessagesJSONKeepalive(c, time.Millisecond)
	defer stop()
	waitClaudeJSONHeartbeat(t, c)
	c.Header("X-Request-Id", "response-1")
	before := rec.Body.Len()
	time.Sleep(10 * time.Millisecond)
	require.Equal(t, before, rec.Body.Len())
	c.JSON(http.StatusOK, gin.H{"type": "message"})
	require.True(t, json.Valid(rec.Body.Bytes()))
}

func TestClaudeMessagesJSONKeepalive_ContextCancellation(t *testing.T) {
	c, rec := claudeJSONKeepaliveContext()
	ctx, cancel := context.WithCancel(c.Request.Context())
	c.Request = c.Request.WithContext(ctx)
	stop := StartClaudeMessagesJSONKeepalive(c, time.Hour)
	cancel()
	stop()
	require.Empty(t, rec.Body.String())
}

func TestClaudeMessagesJSONKeepalive_RealHTTPClientParsesOneJSON(t *testing.T) {
	router := gin.New()
	router.POST("/v1/messages", func(c *gin.Context) {
		stop := StartClaudeMessagesJSONKeepalive(c, 10*time.Millisecond)
		defer stop()
		time.Sleep(70 * time.Millisecond)
		c.JSON(http.StatusOK, gin.H{"type": "message", "content": []gin.H{{"type": "text", "text": "ok"}}})
	})
	server := httptest.NewServer(router)
	defer server.Close()
	response, err := http.Post(server.URL+"/v1/messages", "application/json", strings.NewReader(`{"stream":false}`))
	require.NoError(t, err)
	defer response.Body.Close()
	prefix := make([]byte, 2)
	_, err = io.ReadFull(response.Body, prefix)
	require.NoError(t, err)
	require.Equal(t, " \n", string(prefix))
	rest, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	body := append(prefix, rest...)
	require.True(t, json.Valid(body), string(body))
	require.Equal(t, "ok", gjson.GetBytes(body, "content.0.text").String())
}
