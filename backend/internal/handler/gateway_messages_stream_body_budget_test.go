//go:build unit

package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type messagesBodyBudgetUpstream struct{ streamBodyBudgetUpstream }

func (u *messagesBodyBudgetUpstream) DoWithTLS(req *http.Request, proxy string, account int64, capacity int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxy, account, capacity)
}

func TestMessagesAdmitsSecondRequestWhileStreamingPreservesPartialBilling(t *testing.T) {
	input := `{"model":"claude-sonnet-4.5","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":""},{"type":"text","text":"` + strings.Repeat("x", 16<<10) + `"}]}]}`
	budget := httputil.NewBodyMemoryBudget(int64(len(input) + len(input)/2))
	reader, writer := io.Pipe()
	started := make(chan struct{})
	wireHashes := make(chan string, 2)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wire, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading upload: %v", err)
			return
		}
		wireHashes <- service.HashUsageRequestPayload(wire)
		firstAttempt := calls.Add(1) == 1
		requestID := "messages-b"
		if firstAttempt {
			requestID = "messages-a"
		}
		w.Header().Set("X-Request-Id", requestID)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		if !firstAttempt {
			_, _ = io.WriteString(w, compatStreamUsagePartialStream+compatStreamUsageCompletion)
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
	upstream := &messagesBodyBudgetUpstream{streamBodyBudgetUpstream{server: server}}
	cfg := &config.Config{}
	groupID := int64(9410)
	group := &service.Group{ID: groupID, Hydrated: true, Platform: service.PlatformAnthropic, Status: service.StatusActive, RateMultiplier: 1}
	account := &service.Account{
		ID: 9411, Platform: service.PlatformAnthropic, Type: service.AccountTypeAPIKey,
		Status: service.StatusActive, Schedulable: true, Concurrency: 4,
		Credentials: map[string]any{"api_key": "test-token"}, Extra: map[string]any{"anthropic_passthrough": true},
		AccountGroups: []service.AccountGroup{{AccountID: 9411, GroupID: groupID}},
	}
	snapshot := service.NewSchedulerSnapshotService(&fakeSchedulerCache{accounts: []*service.Account{account}}, nil, nil, nil, nil)
	logs := &openAIWSUsageHandlerUsageLogRepoStub{created: make(chan *service.UsageLog, 4)}
	bills := &compatStreamUsageBillingRepo{}
	rates := service.NewBillingService(cfg, nil)
	billing := service.NewBillingCacheService(newHandlerInflightCache(100), nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	gateway := service.NewGatewayService(
		nil, &fakeGroupRepo{group: group}, logs, bills, nil, nil, nil, nil, cfg,
		snapshot, nil, rates, nil, nil, nil, upstream, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
	)
	h := &GatewayHandler{gatewayService: gateway, billingCacheService: billing, cfg: cfg, maxAccountSwitches: 1,
		concurrencyHelper: NewConcurrencyHelper(service.NewConcurrencyService(&fakeConcurrencyCache{}), SSEPingFormatClaude, 0)}
	router := gin.New()
	router.POST("/v1/messages", middleware.RequestBodyLimit(1<<20, budget), middleware.RejectConflictingRequestFields(), func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 9412, UserID: 9413, GroupID: &groupID, Group: group, User: &service.User{ID: 9413, Balance: 100, Concurrency: 4}})
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 9413, Concurrency: 4})
		h.Messages(c)
	})
	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(input))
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
		case <-time.After(8 * time.Second):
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
	require.Equal(t, http.StatusServiceUnavailable, send().Code, "retryable pre-output request still owns its body")
	_, err := io.WriteString(writer, compatStreamUsagePartialStream)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		ctx, cleanup := httputil.WithRequestBodyMemoryBudget(context.Background(), budget)
		defer cleanup()
		return httputil.ReserveRequestBodyMemory(ctx, int64(len(input)+1)) == nil
	}, 4*time.Second, 10*time.Millisecond, "body budget was not released while stream remained open")
	second := send()
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	require.Contains(t, second.Body.String(), "message_stop")
	_, err = io.WriteString(writer, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"}}\n\n")
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("first stream did not complete")
	}
	require.Contains(t, first.Body.String(), "Overloaded")
	require.NotContains(t, first.Body.String(), "message_stop")
	require.Equal(t, int32(2), calls.Load(), "committed partial stream must not retry")
	require.Len(t, logs.created, 2)
	require.Len(t, bills.commands, 2)
	wireHash := <-wireHashes
	require.Equal(t, wireHash, <-wireHashes)
	require.NotEqual(t, service.HashUsageRequestPayload([]byte(input)), wireHash, "empty block sanitizer must change wire hash")
	for i, charge := range bills.commands {
		wantOutput := 7
		if i == 1 {
			wantOutput = 1
		}
		want := service.UsageTokens{InputTokens: 12, OutputTokens: wantOutput}
		cost, err := rates.CalculateCost("claude-sonnet-4.5", want, 1)
		require.NoError(t, err)
		usage := <-logs.created
		require.Equal(t, 12, charge.InputTokens)
		require.Equal(t, wantOutput, charge.OutputTokens)
		require.Equal(t, wireHash, charge.RequestPayloadHash, "early release must preserve accepted-wire dedup hash")
		require.Equal(t, wantOutput, usage.OutputTokens)
		require.Positive(t, cost.ActualCost)
		require.InDelta(t, cost.ActualCost, charge.BalanceCost, 1e-12)
		require.InDelta(t, cost.ActualCost, usage.ActualCost, 1e-12)
	}
}
