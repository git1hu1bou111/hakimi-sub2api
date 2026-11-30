//go:build unit

package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Exercise the real HTTP transport's upload-completion and close callbacks.
type streamBodyBudgetUpstream struct {
	service.HTTPUpstream
	server *httptest.Server
}

func (u *streamBodyBudgetUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	target, err := url.Parse(u.server.URL)
	if err != nil {
		return nil, err
	}
	upload := req.Clone(req.Context())
	upload.URL.Scheme, upload.URL.Host = target.Scheme, target.Host
	return u.server.Client().Do(upload)
}

func TestResponsesAdmitsSecondRequestWhileFirstAnswerIsStreaming(t *testing.T) {
	input := `{"model":"gpt-5.1","stream":true,"instructions":"Reply briefly","input":"` + strings.Repeat("x", 16<<10) + `"}`
	budget := httputil.NewBodyMemoryBudget(int64(len(input) + len(input)/2))
	reader, writer := io.Pipe()
	started := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Errorf("reading upload: %v", err)
			return
		}
		firstAttempt := calls.Add(1) == 1
		requestID := "request-b"
		if firstAttempt {
			requestID = "request-a"
		}
		w.Header().Set("X-Request-Id", requestID)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		if !firstAttempt {
			_, _ = io.WriteString(w, openAIPassthroughKeepaliveSuccessSSE)
			return
		}
		close(started)
		var buf [4096]byte
		for {
			n, err := reader.Read(buf[:])
			if n > 0 {
				_, _ = w.Write(buf[:n])
				w.(http.Flusher).Flush()
			}
			if err != nil {
				return
			}
		}
	}))
	defer server.Close()
	upstream := &streamBodyBudgetUpstream{server: server}
	cfg := &config.Config{}
	logs := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 4)}
	bills := &compatStreamUsageBillingRepo{}
	rates := service.NewBillingService(cfg, nil)
	billing := service.NewBillingCacheService(newHandlerInflightCache(100), nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	account := service.Account{
		ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: true, Concurrency: 4,
		Credentials: map[string]any{"api_key": "test-token"},
	}
	gateway := service.NewOpenAIGatewayService(
		openAIImagesFailoverAccountRepo{accounts: []service.Account{account}}, logs, bills, nil, nil, nil, nil, cfg,
		nil, nil, rates, nil, nil, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil,
	)
	h := NewOpenAIGatewayHandler(gateway, service.NewConcurrencyService(&fakeConcurrencyCache{}), billing,
		service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
	router := gin.New()
	router.POST("/v1/responses", middleware.RequestBodyLimit(1<<20, budget), middleware.RejectConflictingRequestFields(), func(c *gin.Context) {
		groupID := int64(3135)
		c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{
			ID: 99, UserID: 100, GroupID: &groupID,
			Group: &service.Group{ID: groupID, Platform: service.PlatformOpenAI, RateMultiplier: 1, Status: service.StatusActive},
			User:  &service.User{ID: 100, Balance: 100, Concurrency: 4},
		})
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 100, Concurrency: 4})
		h.Responses(c)
	})
	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(input))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	done := make(chan struct{})
	var first *httptest.ResponseRecorder
	go func() { defer close(done); first = send() }()
	defer func() {
		_ = writer.Close()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("first request did not finish")
		}
	}()
	select {
	case <-started:
	case <-done:
		t.Fatalf("first request did not reach upstream: %d %s", first.Code, first.Body.String())
	case <-time.After(8 * time.Second):
		t.Fatal("first request did not reach upstream")
	}
	require.Equal(t, http.StatusServiceUnavailable, send().Code, "input needed for pre-output retry")
	_, err := io.WriteString(writer, "event: response.output_text.delta\n"+`data: {"type":"response.output_text.delta","delta":"hello"}`+"\n\n")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		ctx, cleanup := httputil.WithRequestBodyMemoryBudget(context.Background(), budget)
		defer cleanup()
		return httputil.ReserveRequestBodyMemory(ctx, int64(len(input)+1)) == nil
	}, 4*time.Second, 10*time.Millisecond, "input still reserved after output was delivered")
	second := send()
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	require.Contains(t, second.Body.String(), "response.completed")
	_, err = io.WriteString(writer, "event: response.incomplete\n"+`data: {"type":"response.incomplete","response":{"id":"resp_a","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":21,"output_tokens":4,"input_tokens_details":{"cached_tokens":3}}}}`+"\n\n")
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("first stream did not complete")
	}
	require.Equal(t, http.StatusOK, first.Code)
	require.Contains(t, first.Body.String(), "response.incomplete")
	require.NotContains(t, first.Body.String(), "response.completed")
	require.Equal(t, int32(2), calls.Load())
	require.Len(t, logs.created, 2)
	require.Len(t, bills.commands, 2)
	require.NotEqual(t, bills.commands[0].RequestID, bills.commands[1].RequestID)
	expectedTokens := []service.UsageTokens{
		{InputTokens: 1, OutputTokens: 1},
		{InputTokens: 18, OutputTokens: 4, CacheReadTokens: 3},
	}
	for i, charge := range bills.commands {
		want := expectedTokens[i]
		cost, err := rates.CalculateCost("gpt-5.1", want, 1)
		require.NoError(t, err)
		usage := <-logs.created
		require.Equal(t, want.InputTokens, charge.InputTokens)
		require.Equal(t, want.OutputTokens, charge.OutputTokens)
		require.Equal(t, want.CacheReadTokens, charge.CacheReadTokens)
		require.Equal(t, want.InputTokens, usage.InputTokens)
		require.Equal(t, want.OutputTokens, usage.OutputTokens)
		require.Equal(t, want.CacheReadTokens, usage.CacheReadTokens)
		require.Equal(t, service.HashUsageRequestPayload([]byte(input)), charge.RequestPayloadHash)
		require.Positive(t, cost.ActualCost)
		require.InDelta(t, cost.ActualCost, charge.BalanceCost, 1e-12)
		require.InDelta(t, cost.ActualCost, usage.ActualCost, 1e-12)
	}
}
