//go:build unit

package service

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIntelligenceStreamEnvelopeVariants(t *testing.T) {
	end := intelligenceTestCompleted("21")
	done := strings.Replace(end, "response.completed", "response.done", 1)
	delta := `data: {"type":"response.output_text.delta","delta":"21"}`
	queued := `data: {"type":"response.queued","response":{"status":"queued"}}`
	frames := func(values ...string) string { return strings.Join(values, "\n\n") + "\n\n" }
	for _, tc := range []struct{ name, body, status, reason string }{
		{"json", `{"object":"response","status":"completed","output_text":"21"}`, "green", "answer_21"},
		{"json status omitted", `{"output_text":"21"}`, "green", "answer_21"},
		{"json not finished", `{"status":"in_progress","output_text":"21"}`, "red", "response_error"},
		{"json error", `{"error":{"message":"upstream"},"output_text":"21"}`, "red", "response_error"},
		{"json partial", `{"output_text":"21"`, "red", "invalid_response:json"},
		{"json event without end", `{"type":"response.output_text.delta","delta":"21"}`, "red", "response_error"},
		{"queue and extension fields", frames(queued, `data: {"type":"response.audio.done","delta":{"audio":false}}`, `data: {"type":"response.metadata","text":{"x":1}}`, end), "green", "answer_21"},
		{"sparse text done", frames(delta, `data: {"type":"response.output_text.done"}`, `data: {"type":"response.completed","response":{"status":"completed"}}`), "green", "answer_21"},
		{"heartbeat", frames("event: ping\ndata: ping", end), "green", "answer_21"},
		{"duplicate completion", frames(end, done), "green", "answer_21"},
		{"conflicting answer", frames(end, intelligenceTestCompleted("22")), "red", "invalid_response:conflicting_end"},
		{"other ID", frames(end, strings.Replace(done, "resp_test", "resp_other", 1)), "red", "invalid_response:conflicting_end"},
		{"terminal error", frames(end, `data: {"type":"response.failed"}`), "red", "response_error"},
		{"error without type", frames(end, `data: {"error":{"message":"private"}}`), "red", "response_error"},
		{"invalid text event", frames(`data: {"type":"response.output_text.delta","delta":{"x":1}}`, end), "red", "invalid_response:text_frame"},
		{"no response", frames(`data: {"type":"response.completed"}`), "red", "invalid_response:termination"},
		{"queue only", frames(queued, "data: [DONE]"), "red", "stream_incomplete"},
		{"late additional text", frames(end, delta), "red", "invalid_response:sequence"},
		{"malformed", frames("data: broken", end), "red", "invalid_response:malformed_event"},
		{"empty", "", "red", "empty_response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyIntelligenceStream(tc.body)
			require.Equal(t, tc.status, got.Status)
			require.Equal(t, tc.reason, got.Detail)
			if strings.HasPrefix(tc.reason, "invalid_response") {
				require.True(t, intelligenceRetryable(got))
				require.Equal(t, "invalid_response", FingerprintReason(got.Detail))
			}
		})
	}
	require.Equal(t, "queue_timeout", intelligenceTimeoutReason(frames(queued, `data: {"type":"response.audio.done"}`)))
	require.Equal(t, "timeout", intelligenceTimeoutReason(frames(queued, delta)))
	require.Equal(t, "queue_timeout", FingerprintReason("queue_timeout_after_retry_2"))
}
