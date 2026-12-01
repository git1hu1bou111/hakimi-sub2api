package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type usageValidationUpstream struct {
	anthropicHTTPUpstreamRecorder
	calls int
}

func (u *usageValidationUpstream) Do(req *http.Request, proxyURL string, accountID int64, concurrency int) (*http.Response, error) {
	u.calls++
	return u.anthropicHTTPUpstreamRecorder.Do(req, proxyURL, accountID, concurrency)
}

func (u *usageValidationUpstream) DoWithTLS(req *http.Request, proxyURL string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxyURL, accountID, concurrency)
}

// Exercise Forward's result contract: the handler submits a nonnil result for
// billing even when it accompanies an error. Missing metering must not return
// a zero-valued result through that entry point.
func TestGatewayForwardUsageValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, passthrough := range []bool{false, true} {
		mode := "ordinary"
		if passthrough {
			mode = "passthrough"
		}
		for _, tc := range []struct {
			name    string
			stream  bool
			body    string
			wantErr bool
			partial bool
			input   int
			output  int
		}{
			{
				name:    "missing stream usage",
				stream:  true,
				body:    "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-opus-5-5\"}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
				wantErr: true,
			},
			{
				name:   "terminal usage recovered",
				stream: true,
				body:   "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-opus-5-5\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\",\"usage\":{\"input_tokens\":532,\"output_tokens\":174}}\n\n",
				input:  532,
				output: 174,
			},
			{
				name:   "explicit zero remains valid",
				stream: true,
				body:   "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			},
			{
				name:    "missing nonstream usage",
				body:    `{"type":"message","model":"claude-opus-5-5","content":[{"type":"text","text":"hello"}]}`,
				wantErr: true,
			},
			{
				name:   "nonstream usage retained",
				body:   `{"type":"message","model":"claude-opus-5-5","content":[{"type":"text","text":"hello"}],"usage":{"input_tokens":532,"output_tokens":174}}`,
				input:  532,
				output: 174,
			},
			{
				name:    "nonstream error preserves metered usage",
				body:    `{"type":"error","error":{"type":"api_error","message":"provider error"},"usage":{"input_tokens":532,"output_tokens":174}}`,
				wantErr: true,
				partial: true,
				input:   532,
				output:  174,
			},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				account := newAnthropicAPIKeyAccountForTest()
				account.Extra["anthropic_passthrough"] = passthrough
				request := []byte(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hello"}]}`)
				if tc.stream {
					request = []byte(`{"model":"claude-opus-5-5","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
				}
				parsed, err := ParseGatewayRequest(NewRequestBodyRef(request), PlatformAnthropic)
				require.NoError(t, err)
				contentType := "application/json"
				if tc.stream {
					contentType = "text/event-stream"
				}
				upstream := &usageValidationUpstream{anthropicHTTPUpstreamRecorder: anthropicHTTPUpstreamRecorder{
					resp: &http.Response{StatusCode: http.StatusOK, Header: http.Header{
						"Content-Type": []string{contentType}, "X-Oneapi-Request-Id": []string{"metering-origin-id"},
					}, Body: io.NopCloser(strings.NewReader(tc.body))},
				}}
				svc := newForwardPartialUsageServiceForTest(nil)
				svc.httpUpstream = upstream
				result, err := svc.Forward(context.Background(), c, account, parsed)
				require.Equal(t, 1, upstream.calls, "metering failure must not replay generation")
				if tc.wantErr {
					require.Error(t, err)
					var failover *UpstreamFailoverError
					require.False(t, errors.As(err, &failover))
					if tc.partial {
						require.NotNil(t, result)
						require.False(t, result.Stream)
						require.Equal(t, tc.input, result.Usage.InputTokens)
						require.Equal(t, tc.output, result.Usage.OutputTokens)
						return
					}
					var missing *anthropicUsageMissingError
					require.ErrorAs(t, err, &missing)
					require.Nil(t, result, "missing usage must never become a successful zero bill")
					require.Contains(t, rec.Body.String(), anthropicUsageMissingCode)
					return
				}
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Equal(t, tc.input, result.Usage.InputTokens)
				require.Equal(t, tc.output, result.Usage.OutputTokens)
				require.True(t, result.Usage.hasReportedUsage())
			})
		}
	}
}

func TestGatewayForwardOrdinaryErrorFrameUsageAfterOutput(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, header := range []string{"event: error\n", ""} {
		for _, disconnected := range []bool{false, true} {
			name := header + "/connected"
			if disconnected {
				name = header + "/disconnected"
			}
			t.Run(name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				var writer http.ResponseWriter = rec
				if disconnected {
					writer = &disconnectOnMarkerResponseWriter{ResponseRecorder: rec, marker: "client-output"}
				}
				c, _ := gin.CreateTestContext(writer)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				account := newAnthropicAPIKeyAccountForTest()
				account.Extra["anthropic_passthrough"] = false
				account.Extra["record_failed_stream_usage"] = true
				request := []byte(`{"model":"claude-opus-5-5","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
				parsed, err := ParseGatewayRequest(NewRequestBodyRef(request), PlatformAnthropic)
				require.NoError(t, err)
				body := "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"client-output\"}}\n\n" +
					header + "data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"},\"usage\":{\"input_tokens\":532,\"output_tokens\":174}}\n\n"
				upstream := &usageValidationUpstream{anthropicHTTPUpstreamRecorder: anthropicHTTPUpstreamRecorder{resp: &http.Response{
					StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(body)),
				}}}
				svc := newForwardPartialUsageServiceForTest(nil)
				svc.httpUpstream = upstream
				before := c.Writer.Size()
				result, err := svc.Forward(context.Background(), c, account, parsed)
				require.Error(t, err)
				require.Equal(t, 1, upstream.calls)
				var failover *UpstreamFailoverError
				if disconnected {
					require.False(t, errors.As(err, &failover), "a disconnected client must not receive a retry signal")
					require.NotNil(t, result)
					require.True(t, result.ClientDisconnect)
				} else {
					// Existing SSE error handling retains a deferred partial record.
					// The handler's written-byte guard forbids replay after this output.
					require.ErrorAs(t, err, &failover)
					require.NotEqual(t, before, c.Writer.Size())
					require.Nil(t, result)
					result = failover.PartialResult
					require.NotNil(t, result)
				}
				require.True(t, result.Stream)
				require.Equal(t, 532, result.Usage.InputTokens)
				require.Equal(t, 174, result.Usage.OutputTokens)
			})
		}
	}
}
