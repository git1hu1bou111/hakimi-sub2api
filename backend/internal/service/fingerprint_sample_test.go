//go:build unit

package service

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	"github.com/stretchr/testify/require"
)

func TestFingerprintOfficialSamplingParity(t *testing.T) {
	const expected = 300
	event := func(text string) string {
		return fmt.Sprintf("data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\r\n\r\n", text)
	}
	numbers := strings.Repeat("14 39 ", 149) + "51 "
	capText := event(numbers+"3") + event("55, 9 ")
	end := "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"
	broken := "data: {\"type\":\"response.completed\"}\n\n"
	refusal := "data: {\"type\":\"response.refusal.delta\",\"delta\":\"no\"}\n\n"
	meta := "data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"" + strings.Repeat("22 ", 400000) + "\"}\n\n"
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"normal", event(numbers+"3") + end, true},
		{"natural shorter answer", event(strings.Repeat("14 39 ", 100)) + end, true},
		{"missing end after cap", capText, true},
		{"malformed end after cap", capText + broken, true},
		{"metadata over one MiB", meta + capText + broken, true},
		{"partial last number", event(numbers + "3"), false},
		{"error before cap", refusal + capText, false},
		{"no finish and short", event(strings.Repeat("14 39 ", 100)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			official := lmfpd.RequestSample(context.Background(), lmfpd.DetectConfig{BaseURL: server.URL, APIKey: "local-test", Model: "gpt-6.3-astra", Timeout: 5 * time.Second}, lmfpd.Challenge{ID: "test", Prompt: "local", ExpectedCount: expected})
			require.Equal(t, tc.valid, official.Error == nil)
			first := 0
			got, err := readFingerprintSample(strings.NewReader(tc.body), "/v1/responses", "text/event-stream", expected, func() { first++ })
			require.Equal(t, 1, first)
			var sample fingerprintSample
			sample.expected, sample.path = expected, "/v1/responses"
			for raw := []byte(tc.body); len(raw) > 0; {
				n := min(17, len(raw))
				sample.feed(raw[:n], "text/event-stream")
				raw = raw[n:]
			}
			var answer string
			p := sample.result(func(s string) IntelligencePoint { answer = s; return IntelligencePoint{Status: "green"} })
			if !tc.valid {
				require.Error(t, err)
				require.NotEqual(t, "green", p.Status)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "green", p.Status, p.Detail)
			want := fingerprintEvidenceOutput(official.Text, expected)
			require.Equal(t, want, fingerprintEvidenceOutput(got.Answer, expected))
			require.Equal(t, want, fingerprintEvidenceOutput(answer, expected))
			if strings.Contains(tc.body, capText) {
				require.True(t, strings.HasSuffix(want.Text, " 355"))
			}
		})
	}
}

func TestFingerprintPinnedProbeCutsAtSDKCount(t *testing.T) {
	stream := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"" + strings.Repeat("14 39 ", 150) + "\"}"
	upstream := &httpUpstreamRecorder{resp: intelligenceTestStream(stream, "data: {\"type\":\"response.completed\"}")}
	svc := NewChannelMonitorIntelligence(nil, nil, nil, nil, nil, "http://127.0.0.1")
	defer svc.Stop()
	svc.accountTest = &AccountTestService{openaiGatewayService: newOpenAIRejectedFieldTestService(upstream)}
	acct := newOpenAIRejectedFieldTestAccount()
	point, _ := svc.sendAccountProbe(context.Background(), acct, nil, "gpt-6.3-astra", "numbers", 300, func(answer string) IntelligencePoint {
		require.Len(t, lmfpd.ParseNumbers(answer), 300)
		return IntelligencePoint{Status: "green"}
	})
	require.Equal(t, "green", point.Status, point.Detail)
	require.Len(t, upstream.requests, 1)
	for _, key := range []string{"instructions", "max_output_tokens", "reasoning"} {
		require.NotContains(t, string(upstream.lastBody), key)
	}
}

func TestFingerprintSampleLimitsAndHeaders(t *testing.T) {
	first := 0
	s := fingerprintSample{path: "/v1/responses", expected: 300, firstByte: func() { first++ }}
	s.feed(nil, "text/event-stream")
	require.Zero(t, first)
	s.feed([]byte(": ping\n\n"), "text/event-stream")
	require.Equal(t, 1, first)
	s.feed([]byte("data: {\"type\":\"response.queued\"}\n\n"), "text/event-stream")
	require.True(t, s.queued)
	s.feed(bytes.Repeat([]byte("x"), fingerprintFrameLimit+1), "text/event-stream")
	require.Equal(t, "response_too_large", s.problem)
	first = 0
	_, err := readFingerprintSample(strings.NewReader("{\"status\":\"completed\",\"output_text\":\"14 39\"}"), "/v1/responses", "application/json", 300, func() { first++ })
	require.NoError(t, err)
	require.Zero(t, first)
}
