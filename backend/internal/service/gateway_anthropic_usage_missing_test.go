package service

import (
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

func TestAnthropicPassthroughUsageGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name       string
		body       string
		wantInput  int
		wantOutput int
		missing    bool
	}{
		{
			name:    "terminal without usage",
			body:    "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			missing: true,
		},
		{
			name:    "done without usage",
			body:    "data: [DONE]\n\n",
			missing: true,
		},
		{
			name:    "terminal invalid token values",
			body:    "event: message_stop\ndata: {\"usage\":{\"input_tokens\":true,\"output_tokens\":1.5}}\n\n",
			missing: true,
		},
		{
			name: "explicit zero is reported usage",
			body: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		},
		{
			name:       "terminal-only cumulative usage",
			body:       "event: message_stop\ndata: {\"type\":\"message_stop\",\"usage\":{\"input_tokens\":532,\"output_tokens\":174}}\n\n",
			wantInput:  532,
			wantOutput: 174,
		},
		{
			name:       "terminal multiline data without json type",
			body:       "event: message_stop\ndata: {\"usage\":{\ndata: \"input_tokens\":532,\ndata: \"output_tokens\":174}}\n\n",
			wantInput:  532,
			wantOutput: 174,
		},
		{
			name:       "terminal usage at eof",
			body:       "event: message_stop\ndata: {\"type\":\"message_stop\",\"usage\":{\"input_tokens\":532,\"output_tokens\":174}}",
			wantInput:  532,
			wantOutput: 174,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			svc := &GatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}}
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(tc.body))}
			got, err := svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, newAnthropicAPIKeyAccountForTest(), time.Now(), "claude-opus-5-5")
			require.NotNil(t, got)
			if tc.missing {
				var missing *anthropicUsageMissingError
				require.ErrorAs(t, err, &missing)
				require.Contains(t, rec.Body.String(), anthropicUsageMissingCode)
				require.NotContains(t, rec.Body.String(), "event: message_stop")
				require.NotContains(t, rec.Body.String(), "data: [DONE]")
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.wantInput, got.usage.InputTokens)
			require.Equal(t, tc.wantOutput, got.usage.OutputTokens)
			require.True(t, got.usage.hasReportedUsage())
			wantBody := tc.body
			if !strings.HasSuffix(wantBody, "\n") {
				wantBody += "\n"
			}
			require.Equal(t, wantBody, rec.Body.String())
		})
	}
}

func TestAnthropicPassthroughMultilineConfiguredEventBudget(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := "event: message_stop\ndata: {\"usage\":{\n" + strings.Repeat("data:    \n", 30) +
		"data: \"input_tokens\":532,\n" +
		"data: \"output_tokens\":174}}\n\n"
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	svc := &GatewayService{cfg: &config.Config{Gateway: config.GatewayConfig{MaxLineSize: 128, SSEEventMaxBytes: 4096}}}
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body))}
	got, err := svc.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, newAnthropicAPIKeyAccountForTest(), time.Now(), "claude-opus-5-5")
	require.NoError(t, err)
	require.Equal(t, 532, got.usage.InputTokens)
	require.Equal(t, 174, got.usage.OutputTokens)
	require.Equal(t, body, rec.Body.String())
}

func TestAnthropicPassthroughRepeatedTerminalUsage(t *testing.T) {
	usage := &ClaudeUsage{}
	snapshot := `{"type":"message_stop","usage":{"input_tokens":532,"output_tokens":174}}`
	parseSSEUsagePassthrough(snapshot, usage)
	parseSSEUsagePassthrough(snapshot, usage)
	require.Equal(t, 532, usage.InputTokens)
	require.Equal(t, 174, usage.OutputTokens)
	require.True(t, usage.hasReportedUsage())
}

func TestAnthropicPassthroughNonStreamUsageGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name   string
		body   string
		failed bool
	}{
		{name: "missing", body: `{"type":"message","content":[]}`, failed: true},
		{name: "empty", body: `{"type":"message","usage":{}}`, failed: true},
		{name: "explicit zero", body: `{"type":"message","usage":{"input_tokens":0,"output_tokens":0}}`},
		{name: "reported", body: `{"type":"message","usage":{"input_tokens":532,"output_tokens":174}}`},
		{name: "error with explicit zero", body: `{"type":"error","error":{"type":"api_error","message":"failed"},"usage":{"input_tokens":0,"output_tokens":0}}`, failed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			svc := &GatewayService{cfg: &config.Config{}}
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body))}
			usage, err := svc.handleNonStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, newAnthropicAPIKeyAccountForTest())
			if tc.failed {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, usage)
			require.True(t, usage.hasReportedUsage())
			require.Equal(t, tc.body, rec.Body.String())
		})
	}
}

func TestAnthropicPassthroughErrorCannotBecomeZeroSuccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, stream := range []bool{true, false} {
		name := "nonstream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			body := `{"type":"error","error":{"type":"api_error","message":"failed"},"usage":{"input_tokens":11,"output_tokens":0}}`
			contentType := "application/json"
			if stream {
				body = "event: error\ndata: " + body + "\n\n"
				contentType = "text/event-stream"
			}
			upstream := &anthropicHTTPUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body))}}
			svc := newForwardPartialUsageServiceForTest(upstream)
			requestBody := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}]}`)
			result, err := svc.forwardAnthropicAPIKeyPassthrough(context.Background(), c, newAnthropicAPIKeyAccountForTest(), requestBody, "claude-opus-5-5", "claude-opus-5-5", stream, time.Now())
			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.NotErrorAs(t, err, &failover)
			require.NotNil(t, result)
			require.Equal(t, 11, result.Usage.InputTokens, "failed requests must retain measured usage")
			require.Equal(t, stream, result.Stream)
			require.True(t, IsResponseCommitted(c))
		})
	}
}

func TestAnthropicPassthroughCompletionTokensFallback(t *testing.T) {
	for _, snapshot := range []struct {
		name  string
		usage string
		want  int
	}{
		{name: "alias only", usage: `{"prompt_tokens":532,"completion_tokens":174}`, want: 174},
		{name: "native wins", usage: `{"input_tokens":532,"output_tokens":7,"completion_tokens":174}`, want: 7},
		{name: "native zero wins", usage: `{"input_tokens":532,"output_tokens":0,"completion_tokens":174}`, want: 0},
		{name: "native null falls back", usage: `{"input_tokens":532,"output_tokens":null,"completion_tokens":174}`, want: 174},
		{name: "native invalid type falls back", usage: `{"input_tokens":532,"output_tokens":true,"completion_tokens":174}`, want: 174},
		{name: "native fraction falls back", usage: `{"input_tokens":532,"output_tokens":1.5,"completion_tokens":174}`, want: 174},
	} {
		t.Run(snapshot.name, func(t *testing.T) {
			body := []byte(`{"usage":` + snapshot.usage + `}`)
			usage := parseClaudeUsageFromResponseBody(body)
			require.Equal(t, snapshot.want, usage.OutputTokens)
			require.True(t, usage.hasReportedUsage())
			stream := &ClaudeUsage{}
			parseSSEUsagePassthrough(string(body), stream)
			require.Equal(t, snapshot.want, stream.OutputTokens)
			require.True(t, stream.hasReportedUsage())
		})
	}
}
