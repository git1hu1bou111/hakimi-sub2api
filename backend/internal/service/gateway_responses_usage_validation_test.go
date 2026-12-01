//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestResponsesAnthropicUsageValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	start := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_meter\",\"model\":\"claude-opus-5-5\",\"content\":[]}}\n\n"
	for _, streaming := range []bool{false, true} {
		for _, tc := range []struct {
			name    string
			tail    string
			missing bool
			output  int
			input   int
		}{
			{name: "missing", tail: "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", missing: true},
			{name: "unrelated", tail: "event: message_stop\ndata: {\"type\":\"message_stop\",\"usage\":{\"speed\":\"fast\"}}\n\n", missing: true},
			{name: "explicit zero", tail: "event: message_stop\ndata: {\"type\":\"message_stop\",\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}\n\n"},
			{name: "terminal usage without final blank", tail: "event: message_stop\ndata: {\"type\":\"message_stop\",\"usage\":{\"input_tokens\":532,\"output_tokens\":174}}", input: 532, output: 174},
			{name: "terminal multiline aliases", tail: "event: message_stop\ndata: {\"type\":\"message_stop\",\ndata: \"usage\":{\"prompt_tokens\":532,\"completion_tokens\":174}}\n\n", input: 532, output: 174},
			{name: "untyped snapshot and DONE", tail: "data: {\"usage\":{\"prompt_tokens\":532,\"completion_tokens\":174}}\n\ndata: [DONE]", input: 532, output: 174},
			{name: "native zero precedes alias", tail: "event: message_stop\ndata: {\"type\":\"message_stop\",\"usage\":{\"prompt_tokens\":532,\"output_tokens\":0,\"completion_tokens\":174}}\n\n", input: 532},
			{name: "invalid native fallback", tail: "event: message_stop\ndata: {\"type\":\"message_stop\",\"usage\":{\"prompt_tokens\":532,\"output_tokens\":true,\"completion_tokens\":174}}\n\n", input: 532, output: 174},
			{name: "stop reason before terminal usage", tail: "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\",\"usage\":{\"input_tokens\":532,\"output_tokens\":174}}\n\n", input: 532, output: 174},
			{name: "cumulative output snapshot", tail: "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"input_tokens\":532,\"output_tokens\":174}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\",\"usage\":{\"input_tokens\":532,\"output_tokens\":174}}\n\n", input: 532, output: 174},
			{name: "event name supplies terminal type", tail: "event: message_stop\ndata: {\"usage\":{\"prompt_tokens\":532,\"completion_tokens\":174}}\n\n", input: 532, output: 174},
		} {
			mode := "buffered/"
			if streaming {
				mode = "streaming/"
			}
			t.Run(mode+tc.name, func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}, "X-Oneapi-Request-Id": {"meter-response"}}, Body: io.NopCloser(strings.NewReader(start + tc.tail))}
				var result *ForwardResult
				var err error
				svc := &GatewayService{}
				account := &Account{ID: 986, Name: "meter-account", Platform: PlatformAnthropic}
				if streaming {
					result, err = svc.handleResponsesStreamingResponse(resp, c, "public-model", "claude-opus-5-5", nil, time.Now(), apicompat.ResponsesClientToolMapping{}, account)
				} else {
					result, err = svc.handleResponsesBufferedStreamingResponse(resp, c, "public-model", "claude-opus-5-5", nil, time.Now(), apicompat.ResponsesClientToolMapping{}, account)
				}
				if tc.missing {
					var missing *anthropicUsageMissingError
					require.ErrorAs(t, err, &missing)
					require.Nil(t, result)
					require.Contains(t, rec.Body.String(), anthropicUsageMissingCode)
					require.NotContains(t, rec.Body.String(), "response.completed")
					ops, ok := GetOpsStreamError(c)
					require.True(t, ok)
					require.Equal(t, !streaming, ops.NonStream)
					attempts, _ := c.Get(OpsUpstreamErrorsKey)
					require.Equal(t, int64(986), attempts.([]*OpsUpstreamErrorEvent)[0].AccountID)
					if streaming {
						require.Contains(t, rec.Body.String(), "response.failed")
					} else {
						require.Equal(t, http.StatusBadGateway, rec.Code)
					}
					return
				}
				require.NoError(t, err)
				require.NotNil(t, result)
				require.True(t, result.Usage.hasReportedUsage())
				require.Equal(t, tc.input, result.Usage.InputTokens)
				require.Equal(t, tc.output, result.Usage.OutputTokens)
				body := rec.Body.String()
				if streaming {
					require.Equal(t, 1, strings.Count(body, "event: response.completed\n"))
					for _, block := range strings.Split(body, "\n\n") {
						for _, line := range strings.Split(block, "\n") {
							if data, ok := extractAnthropicSSEDataLine(line); ok && gjson.Get(data, "type").String() == "response.completed" {
								require.Equal(t, int64(tc.output), gjson.Get(data, "response.usage.output_tokens").Int())
								require.Equal(t, int64(tc.input), gjson.Get(data, "response.usage.input_tokens").Int())
							}
						}
					}
				} else {
					require.Equal(t, int64(tc.output), gjson.Get(body, "usage.output_tokens").Int())
					require.Equal(t, int64(tc.input), gjson.Get(body, "usage.input_tokens").Int())
				}
			})
		}
	}
}

func TestResponsesAnthropicFailureKeepsOnlyActualUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, streaming := range []bool{false, true} {
		for _, metered := range []bool{false, true} {
			mode := "buffered/zero"
			if streaming {
				mode = "streaming/zero"
			}
			if metered {
				mode += "/metered"
			}
			t.Run(mode, func(t *testing.T) {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				usage := ""
				if metered {
					usage = `,"usage":{"input_tokens":532,"output_tokens":174}`
				}
				body := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_error\",\"content\":[]}}\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}" + usage + "}\n\n"
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
				var result *ForwardResult
				var err error
				svc := &GatewayService{}
				if streaming {
					result, err = svc.handleResponsesStreamingResponse(resp, c, "model", "model", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
				} else {
					result, err = svc.handleResponsesBufferedStreamingResponse(resp, c, "model", "model", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
				}
				require.Error(t, err)
				var replay *sseStreamErrorEventError
				require.False(t, errors.As(err, &replay))
				if metered {
					require.NotNil(t, result)
					require.Equal(t, 532, result.Usage.InputTokens)
					require.Equal(t, 174, result.Usage.OutputTokens)
				} else {
					require.Nil(t, result)
				}
				require.NotContains(t, rec.Body.String(), "response.completed")
			})
		}
	}
}

func TestResponsesAnthropicDisconnectedErrorKeepsActualUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	writer := &disconnectOnMarkerResponseWriter{ResponseRecorder: httptest.NewRecorder(), marker: "response.created"}
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	body := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_disc\",\"content\":[]}}\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"},\"usage\":{\"prompt_tokens\":532,\"completion_tokens\":174}}"
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
	result, err := (&GatewayService{}).handleResponsesStreamingResponse(resp, c, "model", "model", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
	require.Error(t, err)
	require.NotNil(t, result)
	require.True(t, result.ClientDisconnect)
	require.Equal(t, 532, result.Usage.InputTokens)
	require.Equal(t, 174, result.Usage.OutputTokens)
	var retry *sseStreamErrorEventError
	require.False(t, errors.As(err, &retry))
	require.Zero(t, writer.writesAfterError)
}

func TestForwardAsResponsesErrorUsageIsPartialWithoutReplay(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, streaming := range []bool{false, true} {
		name := "buffered"
		if streaming {
			name = "streaming"
		}
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			fixture := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_partial\",\"content\":[]}}\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"},\"usage\":{\"prompt_tokens\":532,\"completion_tokens\":174}}\n\n"
			upstream := &usageValidationUpstream{anthropicHTTPUpstreamRecorder: anthropicHTTPUpstreamRecorder{resp: &http.Response{
				StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(fixture)),
			}}}
			svc := newForwardPartialUsageServiceForTest(nil)
			svc.httpUpstream = upstream
			request := []byte(`{"model":"claude-sonnet-4.5","input":"hello"}`)
			if streaming {
				request = []byte(`{"model":"claude-sonnet-4.5","stream":true,"input":"hello"}`)
			}
			result, err := svc.ForwardAsResponses(context.Background(), c, newAnthropicAPIKeyAccountForTest(), request, nil)
			require.Error(t, err)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			require.Equal(t, 1, upstream.calls)
			require.NotNil(t, result)
			require.Equal(t, streaming, result.Stream)
			require.Equal(t, 532, result.Usage.InputTokens)
			require.Equal(t, 174, result.Usage.OutputTokens)
		})
	}
}

func TestResponsesAnthropicHeaderErrorCannotBeSwallowed(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, streaming := range []bool{false, true} {
		name := "buffered"
		if streaming {
			name = "streaming"
		}
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			body := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_header_error\",\"content\":[]}}\n\nevent: error\ndata: {\"type\":\"api_error\",\"message\":\"failed\",\"usage\":{\"prompt_tokens\":532,\"completion_tokens\":174}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
			var result *ForwardResult
			var err error
			svc := &GatewayService{}
			if streaming {
				result, err = svc.handleResponsesStreamingResponse(resp, c, "model", "model", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
			} else {
				result, err = svc.handleResponsesBufferedStreamingResponse(resp, c, "model", "model", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
			}
			require.Error(t, err)
			require.NotNil(t, result)
			require.Equal(t, 532, result.Usage.InputTokens)
			require.Equal(t, 174, result.Usage.OutputTokens)
			require.NotContains(t, rec.Body.String(), "response.completed")
		})
	}
}
