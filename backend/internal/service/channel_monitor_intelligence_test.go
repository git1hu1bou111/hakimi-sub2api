//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestIntelligenceProbe(t *testing.T) {
	for _, tc := range []struct {
		name, body, expected string
		code                 int
	}{
		{"correct", `{"status":"completed","output_text":"21"}`, "green", 200},
		{"trim", `{"output_text":" 21\n"}`, "green", 200},
		{"wrong", `{"output_text":"22"}`, "yellow", 200},
		{"explanation", `{"output_text":"21 because..."}`, "yellow", 200},
		{"decimal", `{"output_text":"21.0"}`, "yellow", 200},
		{"brackets", `{"output_text":"【21】"}`, "yellow", 200},
		{"empty", `{"output_text":""}`, "yellow", 200},
		{"error_envelope", `{"error":{"message":"secret"}}`, "red", 200},
		{"incomplete", `{"status":"incomplete","output_text":"21"}`, "red", 200},
		{"invalid_json", `<html>21</html>`, "red", 200},
		{"http_error", `{"output_text":"21"}`, "red", 503},
		{"reasoning_before_message", `{"output":[{"type":"reasoning","summary":[{"text":"22"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"21"}]}]}`, "green", 200},
		{"reasoning_only", `{"output":[{"type":"reasoning","content":[{"type":"output_text","text":"21"}]}]}`, "yellow", 200},
		{"multiple_text", `{"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"2"},{"type":"output_text","text":"1"}]}]}`, "green", 200},
		{"oversize", `{"output_text":"` + strings.Repeat("x", 1<<20) + `"}`, "red", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				require.Equal(t, "/v1/responses", r.URL.Path)
				require.Equal(t, "Bearer test-only", r.Header.Get("Authorization"))
				var request map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				require.Equal(t, IntelligenceModel, request["model"])
				require.Equal(t, IntelligencePrompt, request["input"])
				require.Equal(t, map[string]any{"effort": "medium"}, request["reasoning"])
				require.Equal(t, "none", request["tool_choice"])
				require.Empty(t, request["tools"])
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			svc := NewChannelMonitorIntelligence(nil, nil, nil, nil, nil, server.URL)
			defer svc.Stop()
			point := svc.probe(context.Background(), "test-only")
			require.Equal(t, tc.expected, point.Status)
			require.NotContains(t, point.Detail, "secret")
		})
	}
}

func TestIntelligenceTimeoutAndRedirect(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(100 * time.Millisecond):
			}
		}))
		defer server.Close()
		svc := NewChannelMonitorIntelligence(nil, nil, nil, nil, nil, server.URL)
		defer svc.Stop()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		result := svc.probe(ctx, "test")
		require.Equal(t, "red", result.Status)
		require.Equal(t, "timeout", result.Detail)
	})
	t.Run("redirect", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://127.0.0.1:1/credential-leak", http.StatusTemporaryRedirect)
		}))
		defer server.Close()
		svc := NewChannelMonitorIntelligence(nil, nil, nil, nil, nil, server.URL)
		defer svc.Stop()
		result := svc.probe(context.Background(), "test")
		require.Equal(t, "red", result.Status)
		require.Equal(t, "http_307", result.Detail)
	})
}

type intelligenceReadStub struct {
	IntelligenceRepository
	ids          []int64
	latest       *IntelligencePoint
	start        time.Time
	end          time.Time
	bucket       time.Duration
	answerIDs    []int64
	answerFilter ChannelMonitorV2Filter
	answerErr    error
}

func (r *intelligenceReadStub) History(_ context.Context, _ string, ids []int64, start, end time.Time, bucket time.Duration) (map[int64][]IntelligencePoint, error) {
	r.ids = ids
	r.start, r.end, r.bucket = start, end, bucket
	return map[int64][]IntelligencePoint{7: {{CheckedAt: time.Now(), Status: "yellow"}}}, nil
}
func (r *intelligenceReadStub) Latest(context.Context, string, int64) (*IntelligencePoint, error) {
	return r.latest, nil
}
func (r *intelligenceReadStub) AnswerBuckets(_ context.Context, _ string, ids []int64, filter ChannelMonitorV2Filter) (map[int64][]IntelligenceAnswerBucket, error) {
	r.answerIDs, r.answerFilter = ids, filter
	if r.answerErr != nil {
		return nil, r.answerErr
	}
	return map[int64][]IntelligenceAnswerBucket{7: {{BucketStart: filter.Start, Passed: 3, Failed: 1}}}, nil
}

func TestIntelligenceAttachOnlyAuthorizedOpenAI(t *testing.T) {
	id1, id2 := int64(7), int64(8)
	repo := &intelligenceReadStub{latest: &IntelligencePoint{CheckedAt: time.Now(), Status: "green"}}
	svc := NewChannelMonitorIntelligence(repo, nil, nil, nil, nil, "http://127.0.0.1")
	defer svc.Stop()
	matrix := &ChannelMonitorV2Matrix{Items: []ChannelMonitorV2MatrixRow{
		{Platform: "openai", GroupID: &id1}, {Platform: "anthropic", GroupID: &id2}, {Platform: "openai"},
	}}
	require.NoError(t, svc.Attach(context.Background(), matrix, ChannelMonitorV2Filter{Bucket: 5 * time.Minute}))
	require.Equal(t, []int64{7}, repo.ids)
	require.Len(t, matrix.Items[0].IntelligenceModels, 2)
	require.Same(t, matrix.Items[0].Intelligence, matrix.Items[0].IntelligenceModels[0])
	require.Equal(t, "gpt-6.2-astra", matrix.Items[0].IntelligenceModels[1].Model)
	require.Empty(t, matrix.Items[1].IntelligenceModels)
	require.Nil(t, repo.answerIDs)
	legacy, err := json.Marshal(matrix.Items[0].Intelligence)
	require.NoError(t, err)
	require.NotContains(t, string(legacy), `"answer_buckets"`)
	require.Equal(t, "green", matrix.Items[0].Intelligence.Status)
	require.Equal(t, "yellow", matrix.Items[0].Intelligence.Points[0].Status)
	require.Equal(t, time.Minute, repo.bucket)
	require.Equal(t, 60*time.Minute, repo.end.Sub(repo.start))
	require.Equal(t, repo.start, matrix.Items[0].Intelligence.WindowStart)
	require.Equal(t, 60, matrix.Items[0].Intelligence.BucketSeconds)
	require.Equal(t, 60, matrix.Items[0].Intelligence.WindowPoints)
	require.Nil(t, matrix.Items[1].Intelligence)
	require.Nil(t, matrix.Items[2].Intelligence)
	repo.latest.CheckedAt = time.Now().Add(-21 * time.Minute)
	require.NoError(t, svc.Attach(context.Background(), matrix, ChannelMonitorV2Filter{Bucket: 5 * time.Minute}))
	require.Equal(t, "stale", matrix.Items[0].Intelligence.Status)
}

func TestIntelligenceAnswerBucketsUseDisplayedGroupWindow(t *testing.T) {
	const bucket = 5 * time.Minute
	id, other, empty := int64(7), int64(8), int64(9)
	start := time.Date(2026, 11, 25, 1, 26, 0, 0, time.UTC)
	coverage := ChannelMonitorV2Coverage{RequestedStart: start, RequestedEnd: start.Add(90 * time.Minute), DataThrough: start.Add(87 * time.Minute)}
	matrix := &ChannelMonitorV2Matrix{Coverage: coverage, Items: []ChannelMonitorV2MatrixRow{
		{Platform: PlatformOpenAI, GroupID: &id}, {Platform: PlatformAnthropic, GroupID: &other},
		{Platform: PlatformOpenAI, GroupID: &empty},
	}}
	repo := &intelligenceReadStub{latest: &IntelligencePoint{CheckedAt: time.Now(), Status: "red"}}
	svc := NewChannelMonitorIntelligence(repo, nil, nil, nil, nil, "")
	defer svc.Stop()
	filter := ChannelMonitorV2Filter{AnswerBuckets: true, TrailingMinutes: true, Bucket: bucket, Start: start.Add(4 * time.Minute), End: start.Add(94 * time.Minute)}
	require.NoError(t, svc.Attach(context.Background(), matrix, filter))
	require.Equal(t, []int64{id, empty}, repo.answerIDs)
	require.Equal(t, coverage.RequestedStart, repo.answerFilter.Start)
	require.Equal(t, coverage.RequestedEnd, repo.answerFilter.End)
	require.True(t, repo.answerFilter.TrailingMinutes)
	require.Equal(t, bucket, repo.answerFilter.Bucket)
	require.Equal(t, []IntelligenceAnswerBucket{{BucketStart: start, Passed: 3, Failed: 1}}, matrix.Items[0].Intelligence.AnswerBuckets)
	require.Equal(t, "red", matrix.Items[0].Intelligence.Status)
	require.Equal(t, "yellow", matrix.Items[0].Intelligence.Points[0].Status)
	require.Nil(t, matrix.Items[1].Intelligence)
	require.Empty(t, matrix.Items[2].Intelligence.AnswerBuckets)
	withoutAnswers, err := json.Marshal(matrix.Items[2].Intelligence)
	require.NoError(t, err)
	require.Contains(t, string(withoutAnswers), `"answer_buckets":[]`)

	repo.answerErr = errors.New("unavailable")
	require.NoError(t, svc.Attach(context.Background(), matrix, filter))
	degraded, err := json.Marshal(matrix.Items[0].Intelligence)
	require.NoError(t, err)
	require.NotContains(t, string(degraded), `"answer_buckets"`)
	require.Equal(t, "red", matrix.Items[0].Intelligence.Status)
	require.NotEmpty(t, matrix.Items[0].Intelligence.Points)
}

func TestIntelligenceMinuteCadence(t *testing.T) {
	now := time.Date(2026, 9, 25, 4, 30, 0, 0, time.UTC)
	require.Equal(t, time.Minute, IntelligenceInterval)
	require.Equal(t, 180*time.Second, IntelligenceTimeout)
	require.GreaterOrEqual(t, intelligenceConcurrency, 6)
	require.True(t, intelligenceProbeDue(nil, now))
	require.False(t, intelligenceProbeDue(&IntelligencePoint{CheckedAt: now}, now.Add(59*time.Second)))
	require.True(t, intelligenceProbeDue(&IntelligencePoint{CheckedAt: now.Add(time.Millisecond)}, now.Add(time.Minute)))
	require.True(t, intelligenceProbeDue(&IntelligencePoint{CheckedAt: now.Add(59 * time.Second)}, now.Add(time.Minute)))
	require.False(t, intelligenceProbeDue(&IntelligencePoint{CheckedAt: now.Add(time.Minute)}, now))
}
