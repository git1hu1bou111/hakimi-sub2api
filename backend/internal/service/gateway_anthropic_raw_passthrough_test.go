package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func newRawPassthroughAccountForTest() *Account {
	return &Account{
		ID:          1095,
		Name:        "raw-passthrough-test",
		Platform:    PlatformAnthropic,
		Type:        AccountTypeAPIKey,
		Concurrency: 1,
		Credentials: map[string]any{
			"api_key":  "upstream-key",
			"base_url": "https://upstream.example",
		},
		Extra: map[string]any{
			"anthropic_raw_passthrough": true,
		},
		Status:      StatusActive,
		Schedulable: true,
	}
}

func newRawPassthroughService(upstream *anthropicHTTPUpstreamRecorder) *GatewayService {
	cfg := &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}
	return &GatewayService{
		cfg:                  cfg,
		responseHeaderFilter: compileResponseHeaderFilter(cfg),
		httpUpstream:         upstream,
		rateLimitService:     &RateLimitService{},
		deferredService:      &DeferredService{},
	}
}

// 1095 验收用例：请求体必须逐字节原样到达上游，查询参数与自定义头保留，认证被替换。
func TestGatewayService_AnthropicRawPassthrough_RequestBodyByteIdentical(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages?beta=true&trace=abc", nil)
	c.Request.Header.Set("Authorization", "Bearer inbound")
	c.Request.Header.Set("X-Api-Key", "inbound-key")
	c.Request.Header.Set("Cookie", "session=secret")
	c.Request.Header.Set("Anthropic-Beta", "context-management-2025-06-27")
	c.Request.Header.Set("X-Client-Custom", "keep-me")

	rawBody := []byte("{\n  \"model\" :  \"claude-sonnet-4-5-20250929\" ,\n  \"stream\": false,\n  \"messages\": [ {\"role\":\"user\",\"content\":[{\"type\":\"text\",\"text\":\"  spaced  \"}]} ],\n  \"metadata\": {\"user_id\": \"u-1\"}\n}\n")
	parsed := &ParsedRequest{
		Body:   NewRequestBodyRef(rawBody),
		Model:  "claude-sonnet-4-5-20250929",
		Stream: false,
	}

	upstream := &anthropicHTTPUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type":               []string{"application/json"},
				"Request-Id":                 []string{"req_upstream_123"},
				"Anthropic-Ratelimit-Input-Tokens-Remaining": []string{"999"},
				"Connection":                 []string{"keep-alive"},
			},
			Body: io.NopCloser(strings.NewReader(`{"id":"msg_1","type":"message","usage":{"input_tokens":9,"output_tokens":1}}`)),
		},
	}
	svc := newRawPassthroughService(upstream)

	result, err := svc.Forward(context.Background(), c, newRawPassthroughAccountForTest(), parsed)
	require.NoError(t, err)
	require.NotNil(t, result)

	// 出站请求体与客户端原始请求体逐字节一致。
	require.True(t, bytes.Equal(rawBody, upstream.lastBody), "request body must be byte-identical")
	require.Equal(t, "beta=true&trace=abc", upstream.lastReq.URL.RawQuery, "client query must be preserved")
	require.Equal(t, "upstream-key", getHeaderRaw(upstream.lastReq.Header, "x-api-key"))
	require.Empty(t, getHeaderRaw(upstream.lastReq.Header, "authorization"))
	require.Empty(t, getHeaderRaw(upstream.lastReq.Header, "cookie"))
	require.Equal(t, "keep-me", getHeaderRaw(upstream.lastReq.Header, "x-client-custom"))
	require.Equal(t, "context-management-2025-06-27", getHeaderRaw(upstream.lastReq.Header, "anthropic-beta"))

	// 响应头不再走白名单：上游 request-id 与限流头必须带回客户端。
	require.Equal(t, "req_upstream_123", rec.Header().Get("Request-Id"))
	require.Equal(t, "999", rec.Header().Get("Anthropic-Ratelimit-Input-Tokens-Remaining"))
	require.Equal(t, http.StatusOK, rec.Code)
}

// 流式响应必须逐字节原样转发，且不插入网关伪造的 ping 事件。
func TestGatewayService_AnthropicRawPassthrough_StreamByteIdentical(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	body := []byte(`{"model":"claude-sonnet-4-5-20250929","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	parsed := &ParsedRequest{Body: NewRequestBodyRef(body), Model: "claude-sonnet-4-5-20250929", Stream: true}

	upstreamSSE := "event: message_start\r\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"usage\":{\"input_tokens\":9}}}\r\n\r\n" +
		": upstream-comment-keep\r\n\r\n" +
		"event: content_block_delta\r\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\r\n\r\n" +
		"event: message_delta\r\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":2}}\r\n\r\n" +
		"event: message_stop\r\ndata: {\"type\":\"message_stop\"}\r\n\r\n"

	upstream := &anthropicHTTPUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": []string{"text/event-stream"},
				"Request-Id":   []string{"req_stream_1"},
				"X-Custom":     []string{"v"},
			},
			Body: io.NopCloser(strings.NewReader(upstreamSSE)),
		},
	}
	svc := newRawPassthroughService(upstream)

	result, err := svc.Forward(context.Background(), c, newRawPassthroughAccountForTest(), parsed)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.True(t, result.Stream)
	require.Equal(t, 9, result.Usage.InputTokens)
	require.Equal(t, 2, result.Usage.OutputTokens)

	require.True(t, bytes.Equal([]byte(upstreamSSE), rec.Body.Bytes()), "stream bytes must be identical")
	require.NotContains(t, rec.Body.String(), `"type": "ping"`, "no synthetic ping")
	require.Equal(t, "req_stream_1", rec.Header().Get("Request-Id"))
	require.Equal(t, "v", rec.Header().Get("X-Custom"))
}

// 上游错误必须原样透传（状态码、头、body），且返回“已写出”哨兵避免 handler 二次改写。
func TestGatewayService_AnthropicRawPassthrough_ErrorPassthrough(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)

	body := []byte(`{"model":"claude-sonnet-4-5-20250929","stream":false,"messages":[]}`)
	parsed := &ParsedRequest{Body: NewRequestBodyRef(body), Model: "claude-sonnet-4-5-20250929"}

	upstreamBody := `{"type":"error","error":{"type":"invalid_request_error","message":"exact upstream text"},"request_id":"req_err_1"}`
	upstream := &anthropicHTTPUpstreamRecorder{
		resp: &http.Response{
			StatusCode: http.StatusBadRequest,
			Header: http.Header{
				"Content-Type": []string{"application/json"},
				"Request-Id":   []string{"req_err_1"},
			},
			Body: io.NopCloser(strings.NewReader(upstreamBody)),
		},
	}
	svc := newRawPassthroughService(upstream)

	_, err := svc.Forward(context.Background(), c, newRawPassthroughAccountForTest(), parsed)
	require.Error(t, err)
	require.True(t, IsRawPassthroughCommitted(err))

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, upstreamBody, rec.Body.String(), "error body must be byte-identical")
	require.Equal(t, "req_err_1", rec.Header().Get("Request-Id"))
}

func TestAccount_IsAnthropicRawPassthroughEnabled(t *testing.T) {
	require.False(t, (*Account)(nil).IsAnthropicRawPassthroughEnabled())
	require.False(t, (&Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Extra: map[string]any{"anthropic_raw_passthrough": true}}).IsAnthropicRawPassthroughEnabled())
	require.False(t, (&Account{Platform: PlatformAnthropic, Type: AccountTypeOAuth, Extra: map[string]any{"anthropic_raw_passthrough": true}}).IsAnthropicRawPassthroughEnabled())
	require.False(t, (&Account{Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Extra: map[string]any{}}).IsAnthropicRawPassthroughEnabled())
	require.True(t, newRawPassthroughAccountForTest().IsAnthropicRawPassthroughEnabled())
}

var _ = time.Second
