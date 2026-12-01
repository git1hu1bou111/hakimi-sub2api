//go:build unit

package service

import (
	"context"
	"errors"
	"fmt"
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

func ccUsageValidationStart(usage string) string {
	if usage != "" {
		usage = `,"usage":` + usage
	}
	return "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_metered\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-opus-5-5\",\"content\":[]" + usage + "}}\n\n"
}

func TestAnthropicCCUsageValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const stop = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	for _, streaming := range []bool{false, true} {
		for _, tc := range []struct {
			name    string
			body    string
			missing bool
			failed  bool
			input   int
			output  int
		}{
			{name: "missing usage", body: ccUsageValidationStart("") + stop, missing: true},
			{name: "unrelated usage", body: ccUsageValidationStart(`{"speed":"fast"}`) + stop, missing: true},
			{name: "explicit zero", body: ccUsageValidationStart(`{"input_tokens":0,"output_tokens":0}`) + stop},
			{name: "terminal usage", body: ccUsageValidationStart("") + "event: message_stop\ndata: {\"type\":\"message_stop\",\"usage\":{\"input_tokens\":532,\"output_tokens\":174}}\n\n", input: 532, output: 174},
			{name: "stop reason precedes terminal usage", body: ccUsageValidationStart("") + "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\",\"usage\":{\"input_tokens\":532,\"output_tokens\":174}}\n\n", input: 532, output: 174},
			{name: "multiline terminal at eof", body: ccUsageValidationStart("") + "event: message_stop\ndata: {\"usage\":{\ndata: \"input_tokens\":532,\ndata: \"output_tokens\":174}}", input: 532, output: 174},
			{name: "untyped snapshot and done", body: ccUsageValidationStart("") + "data: {\"usage\":{\"prompt_tokens\":532,\"completion_tokens\":174}}\n\ndata: [DONE]\n\n", input: 532, output: 174},
			{name: "invalid native output uses alias", body: ccUsageValidationStart(`{"prompt_tokens":532,"output_tokens":true,"completion_tokens":174}`) + stop, input: 532, output: 174},
			{name: "native zero wins over alias", body: ccUsageValidationStart(`{"prompt_tokens":532,"output_tokens":0,"completion_tokens":174}`) + stop, input: 532},
			{name: "error without usage", body: ccUsageValidationStart("") + "data: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"failed\"}}\n\n", failed: true},
			{name: "error retains real usage", body: ccUsageValidationStart("") + "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\",\"message\":\"failed\"},\"usage\":{\"input_tokens\":532,\"output_tokens\":174}}\n\n", failed: true, input: 532, output: 174},
			{name: "error header overrides nonstandard json type", body: "event: error\ndata: {\"type\":\"api_error\",\"message\":\"failed\",\"usage\":{\"output_tokens\":174}}\n\n", failed: true, output: 174},
			{name: "eof without usage", body: ccUsageValidationStart(""), failed: true},
			{name: "eof retains real usage", body: ccUsageValidationStart(`{"input_tokens":532,"output_tokens":174}`), failed: true, input: 532, output: 174},
		} {
			t.Run(fmt.Sprintf("stream=%t/%s", streaming, tc.name), func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Oneapi-Request-Id": {"cc-metered-origin"}}, Body: io.NopCloser(strings.NewReader(tc.body))}
				account := newAnthropicAPIKeyAccountForTest()
				svc := &GatewayService{cfg: &config.Config{}}
				var result *ForwardResult
				var err error
				if streaming {
					result, err = svc.handleCCStreamingFromAnthropic(resp, c, "claude-opus-5-5", "claude-opus-5-5", nil, time.Now(), account)
				} else {
					result, err = svc.handleCCBufferedFromAnthropic(resp, c, "claude-opus-5-5", "claude-opus-5-5", nil, time.Now(), account)
				}
				if tc.missing || tc.failed {
					require.Error(t, err)
					var failover *UpstreamFailoverError
					require.False(t, errors.As(err, &failover))
					var sseRetry *sseStreamErrorEventError
					require.False(t, errors.As(err, &sseRetry))
					require.NotContains(t, rec.Body.String(), "data: [DONE]")
					if tc.missing {
						var missing *anthropicUsageMissingError
						require.ErrorAs(t, err, &missing)
						op, ok := GetOpsStreamError(c)
						require.True(t, ok)
						require.Equal(t, anthropicUsageMissingCode, op.Code)
						require.Equal(t, !streaming, op.NonStream)
					}
					if tc.input == 0 && tc.output == 0 {
						require.Nil(t, result, "unmetered failure must not create a zero bill")
						return
					}
				} else {
					require.NoError(t, err)
				}
				require.NotNil(t, result)
				require.Equal(t, tc.input, result.Usage.InputTokens)
				require.Equal(t, tc.output, result.Usage.OutputTokens)
				require.Equal(t, streaming, result.Stream)
				require.True(t, result.Usage.hasReportedUsage())
			})
		}
	}
}

func TestAnthropicCCForwardMissingUsageDoesNotReplay(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", streaming), func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			upstream := &usageValidationUpstream{anthropicHTTPUpstreamRecorder: anthropicHTTPUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
				Body: io.NopCloser(strings.NewReader(ccUsageValidationStart("") + "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")),
			}}}
			svc := newForwardPartialUsageServiceForTest(nil)
			svc.httpUpstream = upstream
			body := []byte(fmt.Sprintf(`{"model":"claude-opus-5-5","messages":[{"role":"user","content":"hi"}],"stream":%t}`, streaming))
			result, err := svc.ForwardAsChatCompletions(context.Background(), c, newAnthropicAPIKeyAccountForTest(), body, nil)
			require.Error(t, err)
			require.Nil(t, result)
			require.Equal(t, 1, upstream.calls)
		})
	}
}

func TestAnthropicCCMissingUsageAfterDisconnectDoesNotWriteAgain(t *testing.T) {
	gin.SetMode(gin.TestMode)
	writer := &disconnectOnMarkerResponseWriter{ResponseRecorder: httptest.NewRecorder(), marker: ": ping"}
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}},
		Body: io.NopCloser(strings.NewReader("event: ping\ndata: {\"type\":\"ping\"}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))}
	result, err := (&GatewayService{}).handleCCStreamingFromAnthropic(resp, c, "claude-opus-5-5", "claude-opus-5-5", nil, time.Now())
	var missing *anthropicUsageMissingError
	require.ErrorAs(t, err, &missing)
	require.Nil(t, result)
	require.True(t, writer.failed)
	require.Zero(t, writer.writesAfterError)
	require.Zero(t, writer.flushesAfterError)
}
