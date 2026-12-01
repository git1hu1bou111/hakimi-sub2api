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

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAnthropicUsagePresence(t *testing.T) {
	for _, tc := range []struct {
		name string
		json string
		want bool
	}{
		{"absent", "null", false},
		{"empty", `{}`, false},
		{"unrelated", `{"speed":"fast"}`, false},
		{"null values", `{"input_tokens":null,"output_tokens":null}`, false},
		{"wrong type", `{"input_tokens":true,"output_tokens":{}}`, false},
		{"negative", `{"input_tokens":-3}`, false},
		{"fraction", `{"input_tokens":1.5}`, false},
		{"overflow", `{"input_tokens":1e50}`, false},
		{"explicit zero", `{"input_tokens":0,"output_tokens":0}`, true},
		{"integer string", `{"input_tokens":"532"}`, true},
		{"cache only", `{"cache_creation":{"ephemeral_5m_input_tokens":0}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, hasAnthropicUsageFields(gjson.Parse(tc.json)))
		})
	}
}

func TestAnthropicOrdinaryStreamMissingUsageIsFailureBeforeTerminal(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, terminal := range []string{
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		"data: [DONE]\n\n",
		"event: message_stop\n\n",
	} {
		t.Run(terminal, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			body := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-opus-5-5\",\"usage\":{\"speed\":\"fast\"}}}\n\n" + terminal
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Oneapi-Request-Id": {"metering-test-id"}}, Body: io.NopCloser(strings.NewReader(body))}
			svc := newMinimalGatewayService()
			result, err := svc.handleStreamingResponse(context.Background(), resp, c, &Account{ID: 1080, Platform: PlatformAnthropic}, time.Now(), "claude-opus-5-5", "claude-opus-5-5", false)
			var missing *anthropicUsageMissingError
			require.ErrorAs(t, err, &missing)
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			require.NotNil(t, result)
			require.False(t, result.usage.hasReportedUsage())
			require.Nil(t, partialStreamUsageResult(c, resp, result, "claude-opus-5-5", "claude-opus-5-5", time.Now(), err))
			require.Contains(t, rec.Body.String(), anthropicUsageMissingCode)
			require.NotContains(t, rec.Body.String(), terminal)
			streamError, ok := GetOpsStreamError(c)
			require.True(t, ok)
			require.Equal(t, anthropicUsageMissingCode, streamError.Code)
			require.Equal(t, http.StatusOK, streamError.UpstreamStatus)
			attempts, ok := c.Get(OpsUpstreamErrorsKey)
			require.True(t, ok)
			attempt := attempts.([]*OpsUpstreamErrorEvent)[0]
			require.Equal(t, "usage_missing", attempt.Kind)
			require.Equal(t, "metering-test-id", attempt.UpstreamRequestID)
			require.Equal(t, "", attempt.UpstreamResponseBody)
			require.True(t, IsResponseCommitted(c))
		})
	}
}

func TestAnthropicOrdinaryStreamPreservesReportedUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name  string
		body  string
		input int
		out   int
	}{
		{
			name: "explicit zero",
			body: "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		},
		{
			name:  "usage on terminal",
			body:  "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"claude-opus-5-5\"}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\",\"usage\":{\"input_tokens\":532,\"output_tokens\":174}}\n\n",
			input: 532,
			out:   174,
		},
		{
			name:  "event name supplies type",
			body:  "event: message_start\ndata: {\"message\":{\"usage\":{\"input_tokens\":532}}}\n\nevent: message_delta\ndata: {\"usage\":{\"output_tokens\":174}}\n\nevent: message_stop\ndata: {}\n\n",
			input: 532,
			out:   174,
		},
		{
			name:  "untyped usage snapshot",
			body:  "data: {\"usage\":{\"prompt_tokens\":532,\"completion_tokens\":174}}\n\ndata: [DONE]\n\n",
			input: 532,
			out:   174,
		},
		{
			name:  "native zero takes precedence over completion alias",
			body:  "data: {\"usage\":{\"prompt_tokens\":532,\"output_tokens\":0,\"completion_tokens\":174}}\n\ndata: [DONE]\n\n",
			input: 532,
		},
		{
			name:  "null output falls back to completion alias",
			body:  "data: {\"usage\":{\"prompt_tokens\":532,\"output_tokens\":null,\"completion_tokens\":174}}\n\ndata: [DONE]\n\n",
			input: 532,
			out:   174,
		},
		{
			name:  "invalid output type falls back to completion alias",
			body:  "data: {\"usage\":{\"prompt_tokens\":532,\"output_tokens\":true,\"completion_tokens\":174}}\n\ndata: [DONE]\n\n",
			input: 532,
			out:   174,
		},
		{
			name:  "terminal snapshot is cumulative",
			body:  "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":532}}}\n\nevent: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":174}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\",\"usage\":{\"input_tokens\":532,\"output_tokens\":174}}\n\n",
			input: 532,
			out:   174,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(tc.body))}
			result, err := newMinimalGatewayService().handleStreamingResponse(context.Background(), resp, c, &Account{ID: 1080, Platform: PlatformAnthropic}, time.Now(), "claude-opus-5-5", "claude-opus-5-5", false)
			require.NoError(t, err)
			require.True(t, result.usage.hasReportedUsage())
			require.Equal(t, tc.input, result.usage.InputTokens)
			require.Equal(t, tc.out, result.usage.OutputTokens)
			require.NotContains(t, rec.Body.String(), anthropicUsageMissingCode)
			if strings.Contains(tc.body, "event: message_stop") {
				require.Contains(t, rec.Body.String(), "event: message_stop")
			} else {
				require.Contains(t, rec.Body.String(), "data: [DONE]")
			}
			if tc.name == "event name supplies type" {
				require.Contains(t, rec.Body.String(), "data: {\"usage\":{\"output_tokens\":174}}")
			}
		})
	}
}

func TestAnthropicOrdinaryNonStreamUsageValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name          string
		body          string
		missing       bool
		upstreamError bool
		input         int
		output        int
	}{
		{name: "missing", body: `{"type":"message","content":[]}`, missing: true},
		{name: "unrelated", body: `{"type":"message","usage":{"speed":"fast"}}`, missing: true},
		{name: "error JSON", body: `{"type":"error","error":{"type":"api_error"}}`, upstreamError: true},
		{name: "zero metered error JSON", body: `{"type":"error","error":{"type":"api_error"},"usage":{"input_tokens":0,"output_tokens":0}}`, upstreamError: true},
		{name: "partial metered error JSON", body: `{"type":"error","error":{"type":"api_error"},"usage":{"input_tokens":532,"output_tokens":0}}`, upstreamError: true, input: 532},
		{name: "explicit zero", body: `{"type":"message","usage":{"input_tokens":0,"output_tokens":0}}`},
		{name: "native", body: `{"type":"message","usage":{"input_tokens":532,"output_tokens":174}}`, input: 532, output: 174},
		{name: "compatible snapshot", body: `{"type":"message","usage":{"prompt_tokens":532,"completion_tokens":174}}`, input: 532, output: 174},
		{name: "null output fallback", body: `{"type":"message","usage":{"prompt_tokens":532,"output_tokens":null,"completion_tokens":174}}`, input: 532, output: 174},
		{name: "invalid output fallback", body: `{"type":"message","usage":{"prompt_tokens":532,"output_tokens":true,"completion_tokens":174}}`, input: 532, output: 174},
		{name: "native zero precedes alias", body: `{"type":"message","usage":{"prompt_tokens":532,"output_tokens":0,"completion_tokens":174}}`, input: 532},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(tc.body))}
			usage, err := newMinimalGatewayService().handleNonStreamingResponse(context.Background(), resp, c, &Account{ID: 1080, Platform: PlatformAnthropic}, "claude-opus-5-5", "claude-opus-5-5")
			if tc.upstreamError {
				require.ErrorContains(t, err, "Upstream returned an error response")
				if tc.input > 0 {
					require.NotNil(t, usage)
					require.Equal(t, tc.input, usage.InputTokens)
				} else {
					require.Nil(t, usage)
				}
				require.Equal(t, http.StatusBadGateway, rec.Code)
				streamError, ok := GetOpsStreamError(c)
				require.True(t, ok)
				require.Equal(t, "upstream_response_error", streamError.Code)
				require.True(t, streamError.NonStream)
				return
			}
			if tc.missing {
				var missing *anthropicUsageMissingError
				require.ErrorAs(t, err, &missing)
				require.Nil(t, usage)
				require.Equal(t, http.StatusBadGateway, rec.Code)
				require.Contains(t, rec.Body.String(), anthropicUsageMissingCode)
				streamError, ok := GetOpsStreamError(c)
				require.True(t, ok)
				require.True(t, streamError.NonStream)
				return
			}
			require.NoError(t, err)
			require.True(t, usage.hasReportedUsage())
			require.Equal(t, tc.input, usage.InputTokens)
			require.Equal(t, tc.output, usage.OutputTokens)
			require.Equal(t, http.StatusOK, rec.Code)
		})
	}
}

func TestAnthropicOrdinaryStreamDisconnectErrorKeepsPartialUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	writer := &disconnectOnMarkerResponseWriter{ResponseRecorder: httptest.NewRecorder(), marker: "disconnect-here"}
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	body := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":532}}}\n\nevent: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"disconnect-here\"}}\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\n\n"
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
	result, err := newMinimalGatewayService().handleStreamingResponse(context.Background(), resp, c, &Account{ID: 1080, Platform: PlatformAnthropic}, time.Now(), "claude-opus-5-5", "claude-opus-5-5", false)
	require.Error(t, err)
	require.True(t, result.clientDisconnect)
	require.Equal(t, 532, result.usage.InputTokens)
	var retrySignal *sseStreamErrorEventError
	require.False(t, errors.As(err, &retrySignal))
	partial := partialStreamUsageResult(c, resp, result, "claude-opus-5-5", "claude-opus-5-5", time.Now(), err)
	require.NotNil(t, partial)
	require.Equal(t, 532, partial.Usage.InputTokens)
}

func TestAnthropicOrdinaryStreamErrorFrameUsagePreserved(t *testing.T) {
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
				prefix := ""
				if disconnected {
					writer = &disconnectOnMarkerResponseWriter{ResponseRecorder: rec, marker: "disconnect-here"}
					prefix = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"disconnect-here\"}}\n\n"
				}
				c, _ := gin.CreateTestContext(writer)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				body := prefix + header + "data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"},\"usage\":{\"input_tokens\":532,\"output_tokens\":174}}\n\n"
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
				result, err := newMinimalGatewayService().handleStreamingResponse(context.Background(), resp, c, &Account{ID: 1080, Platform: PlatformAnthropic}, time.Now(), "claude-opus-5-5", "claude-opus-5-5", false)
				require.Error(t, err)
				require.Equal(t, disconnected, result.clientDisconnect)
				require.Equal(t, 532, result.usage.InputTokens)
				require.Equal(t, 174, result.usage.OutputTokens)
				var signal *sseStreamErrorEventError
				require.Equal(t, !disconnected, errors.As(err, &signal), "connected streams keep the existing SSE error signal; disconnected streams cannot replay")
				partial := partialStreamUsageResult(c, resp, result, "claude-opus-5-5", "claude-opus-5-5", time.Now(), err)
				require.NotNil(t, partial)
				require.Equal(t, 532, partial.Usage.InputTokens)
				require.Equal(t, 174, partial.Usage.OutputTokens)
			})
		}
	}
}

func TestAnthropicOrdinaryStreamJSONErrorCannotBecomeSuccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, eventHeader := range []string{"", "event: message_stop\n"} {
		t.Run(eventHeader, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			body := "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":532}}}\n\n" +
				eventHeader + "data: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\"}}\n\n" +
				"data: {\"type\":\"message_stop\"}\n\n"
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
			result, err := newMinimalGatewayService().handleStreamingResponse(context.Background(), resp, c, &Account{ID: 1080, Platform: PlatformAnthropic}, time.Now(), "claude-opus-5-5", "claude-opus-5-5", false)
			var signal *sseStreamErrorEventError
			require.ErrorAs(t, err, &signal)
			require.Contains(t, signal.RawData, "overloaded_error")
			require.Equal(t, 532, result.usage.InputTokens)
			require.NotContains(t, rec.Body.String(), "message_stop")
		})
	}
}

func TestAnthropicOrdinaryStreamPendingEventAtEnd(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name    string
		body    string
		readErr error
		wantErr string
	}{
		{"terminal at EOF", `event: message_stop` + "\n" + `data: {"type":"message_stop","usage":{"input_tokens":532,"output_tokens":174}}`, io.EOF, ""},
		{"terminal before read error", `event: message_stop` + "\n" + `data: {"type":"message_stop","usage":{"input_tokens":532,"output_tokens":174}}`, io.ErrUnexpectedEOF, ""},
		{"usage before EOF without terminal", `event: message_delta` + "\n" + `data: {"type":"message_delta","usage":{"input_tokens":532,"output_tokens":174}}`, io.EOF, "missing terminal event"},
		{"usage before read error without terminal", `event: message_delta` + "\n" + `data: {"type":"message_delta","usage":{"input_tokens":532,"output_tokens":174}}`, io.ErrUnexpectedEOF, "stream read error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: &tnErrReader{data: []byte(tc.body), err: tc.readErr}}
			result, err := newMinimalGatewayService().handleStreamingResponse(context.Background(), resp, c, &Account{ID: 1080, Platform: PlatformAnthropic}, time.Now(), "claude-opus-5-5", "claude-opus-5-5", false)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
				var failover *UpstreamFailoverError
				require.False(t, errors.As(err, &failover))
			}
			require.NotNil(t, result)
			require.Equal(t, 532, result.usage.InputTokens)
			require.Equal(t, 174, result.usage.OutputTokens)
			require.Equal(t, 1, strings.Count(rec.Body.String(), `"output_tokens":174`))
		})
	}
}

func TestAnthropicOrdinaryStreamMultilineUsageAndToolRewrite(t *testing.T) {
	c, rec, _ := newToolNameSplitContext(t)
	delta := "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\ndata: \"delta\":{\"type\":\"text_delta\",\"text\":\"use " + toolNameSplitFake + " now\"}}\n\n"
	terminal := "event: message_stop\ndata: {\"type\":\"message_stop\",\ndata: \"usage\":{\"input_tokens\":532,\ndata: \"output_tokens\":174}}"
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(delta + terminal))}
	result, err := newMinimalGatewayService().handleStreamingResponse(context.Background(), resp, c, &Account{ID: 1080, Platform: PlatformAnthropic}, time.Now(), "claude-opus-5-5", "claude-opus-5-5", false)
	require.NoError(t, err)
	require.Equal(t, 532, result.usage.InputTokens)
	require.Equal(t, 174, result.usage.OutputTokens)
	seen := 0
	for _, block := range strings.Split(rec.Body.String(), "\n\n") {
		var dataLines []string
		for _, line := range strings.Split(block, "\n") {
			if data, ok := extractAnthropicSSEDataLine(line); ok {
				dataLines = append(dataLines, data)
			}
		}
		if len(dataLines) == 0 {
			continue
		}
		data := strings.Join(dataLines, "\n")
		require.True(t, gjson.Valid(data), data)
		if gjson.Get(data, "type").String() == "content_block_delta" {
			require.Equal(t, "use read now", gjson.Get(data, "delta.text").String())
		} else {
			require.Equal(t, int64(174), gjson.Get(data, "usage.output_tokens").Int())
		}
		seen++
	}
	require.Equal(t, 2, seen)
}
