//go:build unit

package service

import (
	"context"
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

func TestForceCacheBillingPreservesMeasuredUsage(t *testing.T) {
	for _, cache := range []int{0, 700} {
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("cache=%d/force=%t", cache, force), func(t *testing.T) {
				repo := &openAIRecordUsageLogRepoStub{inserted: true}
				svc := newGatewayRecordUsageServiceForTest(repo, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{})
				original := ClaudeUsage{InputTokens: 493, OutputTokens: 55, CacheReadInputTokens: cache}
				result := &ForwardResult{RequestID: "measured-cache-fixture", Model: "claude-sonnet-4", Usage: original}
				input := &RecordUsageInput{Result: result, APIKey: &APIKey{ID: 501}, User: &User{ID: 601}, Account: &Account{ID: 701, Platform: PlatformGemini}, ForceCacheBilling: force}
				require.NoError(t, svc.RecordUsage(context.Background(), input))
				require.Equal(t, original, result.Usage, "billing must not rewrite observed upstream tokens")
				require.Equal(t, 493, repo.lastLog.InputTokens)
				require.Equal(t, 55, repo.lastLog.OutputTokens)
				require.Equal(t, cache, repo.lastLog.CacheReadTokens)
				require.Equal(t, 1, repo.calls)
				t.Logf("INPUT=493 OUTPUT=55 REAL_CACHE=%d USAGE_ROWS=1 FORCE=%t", cache, force)
			})
		}
	}
}

// Failover must not change measured usage or its price categories.
func TestForceCacheBillingUsesMeasuredCostCategories(t *testing.T) {
	for _, cached := range []int{0, 700} {
		for _, force := range []bool{false, true} {
			t.Run(fmt.Sprintf("cache=%d/force=%t", cached, force), func(t *testing.T) {
				logs := &openAIRecordUsageLogRepoStub{inserted: true}
				users := &openAIRecordUsageUserRepoStub{}
				svc := newGatewayRecordUsageServiceForTest(logs, users, &openAIRecordUsageSubRepoStub{})
				svc.cfg.Default.RateMultiplier = 0.45
				pricing := &PricingService{}
				data, err := pricing.parsePricingData([]byte(`{"gemini-4-hydrogen":{"litellm_provider":"gemini","input_cost_per_token":0.0000015,"output_cost_per_token":0.0000075,"cache_read_input_token_cost":0.000000075}}`))
				require.NoError(t, err)
				pricing.pricingData = data
				svc.billingService = NewBillingService(svc.cfg, pricing)
				result := &ForwardResult{RequestID: "discount-fixture", Model: "gemini-4-hydrogen", Usage: ClaudeUsage{InputTokens: 493, OutputTokens: 55, CacheReadInputTokens: cached}}
				in := &RecordUsageInput{Result: result, APIKey: &APIKey{ID: 501}, User: &User{ID: 601}, Account: &Account{ID: 701, Platform: PlatformGemini}, ForceCacheBilling: force}
				rate := 0.0000015
				wantInput := 493 * rate
				wantCache := float64(cached) * 0.000000075
				wantTotal := wantInput + wantCache + 55*0.0000075
				require.InDelta(t, wantTotal*0.45, svc.QuoteUsageCost(context.Background(), in), 1e-12)
				require.NoError(t, svc.RecordUsage(context.Background(), in))
				got := logs.lastLog
				require.Equal(t, 493, got.InputTokens)
				require.Equal(t, cached, got.CacheReadTokens)
				require.InDelta(t, wantInput, got.InputCost, 1e-12)
				require.InDelta(t, wantCache, got.CacheReadCost, 1e-12)
				require.InDelta(t, wantTotal, got.TotalCost, 1e-12)
				require.InDelta(t, wantTotal*0.45, got.ActualCost, 1e-12)
				require.InDelta(t, got.TotalCost, got.InputCost+got.OutputCost+got.CacheReadCost, 1e-12)
				require.InDelta(t, got.ActualCost, users.lastAmount, 1e-12)
				require.Equal(t, 1, users.deductCalls)
				t.Logf("INPUT=%d OUTPUT=%d REAL_CACHE=%d TOTAL=%.9f CHARGE=%.10f FORCE=%t", got.InputTokens, got.OutputTokens, got.CacheReadTokens, got.TotalCost, got.ActualCost, force)
			})
		}
	}
}

func TestForceCacheBillingRepeatedRecordKeepsBillingFingerprint(t *testing.T) {
	logs := &openAIRecordUsageLogRepoStub{inserted: true}
	ledger := &simpleModeUsageBillingRepoStub{}
	svc := newGatewayRecordUsageServiceWithBillingRepoForTest(logs, ledger, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{})
	original := ClaudeUsage{InputTokens: 493, OutputTokens: 55, CacheReadInputTokens: 700}
	input := &RecordUsageInput{Result: &ForwardResult{RequestID: "same-request", Model: "claude-sonnet-4", Usage: original}, APIKey: &APIKey{ID: 501}, User: &User{ID: 601}, Account: &Account{ID: 701}, ForceCacheBilling: true}
	require.NoError(t, svc.RecordUsage(context.Background(), input))
	require.NoError(t, svc.RecordUsage(context.Background(), input))
	require.Equal(t, original, input.Result.Usage)
	require.Len(t, ledger.seen, 1, "same request still has one billing identity")
	require.Len(t, ledger.cmds, 2)
	require.Equal(t, ledger.cmds[0].BalanceCost, ledger.cmds[1].BalanceCost)
	require.Equal(t, ledger.cmds[0].RequestPayloadHash, ledger.cmds[1].RequestPayloadHash)
	require.Equal(t, 493, logs.lastLog.InputTokens)
	require.Equal(t, 700, logs.lastLog.CacheReadTokens)
}

func TestForceCacheBillingResponseModelPreservesUsage(t *testing.T) {
	logs := &openAIRecordUsageLogRepoStub{inserted: true}
	svc := newGatewayRecordUsageServiceForTest(logs, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{})
	cheaper, pricier, cheapCost, _ := orderedResponseBillingModels(t, svc.billingService, UsageTokens{InputTokens: 493, OutputTokens: 55, CacheReadTokens: 700}, anthropicCheapFixtureModel, anthropicPriceyFixtureModel)
	input := &RecordUsageInput{Result: &ForwardResult{RequestID: "response-model", Model: pricier, UpstreamResponseModel: cheaper, Usage: ClaudeUsage{InputTokens: 493, OutputTokens: 55, CacheReadInputTokens: 700}}, APIKey: &APIKey{ID: 501}, User: &User{ID: 601}, Account: &Account{ID: 701}, ForceCacheBilling: true, ChannelUsageFields: ChannelUsageFields{BillingModelSource: BillingModelSourceResponse}}
	require.NoError(t, svc.RecordUsage(context.Background(), input))
	require.InDelta(t, cheapCost.ActualCost, logs.lastLog.ActualCost, 1e-12)
	require.Equal(t, 493, logs.lastLog.InputTokens)
	require.Equal(t, 700, logs.lastLog.CacheReadTokens)
}

func TestForceCacheBillingAccountStatsUsesMeasuredUsage(t *testing.T) {
	logs := &openAIRecordUsageLogRepoStub{inserted: true}
	svc := newGatewayRecordUsageServiceForTest(logs, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{})
	groupID := int64(909)
	inputPrice, outputPrice, cachePrice := 1e-6, 2e-6, 1e-7
	statsPricing := []ChannelModelPricing{{Models: []string{"claude-sonnet-4"}, BillingMode: BillingModeToken,
		InputPrice: &inputPrice, OutputPrice: &outputPrice, CacheReadPrice: &cachePrice}}
	svc.channelService = newTestChannelServiceForStats(t, &Channel{ID: 1, Status: StatusActive,
		AccountStatsPricingRules: []AccountStatsPricingRule{{GroupIDs: []int64{groupID}, Pricing: statsPricing}}}, groupID, PlatformGemini)
	group := &Group{ID: groupID, Platform: PlatformGemini, RateMultiplier: 1, Hydrated: true}
	input := &RecordUsageInput{Result: &ForwardResult{RequestID: "stats-real-usage", Model: "claude-sonnet-4",
		Usage: ClaudeUsage{InputTokens: 493, OutputTokens: 55, CacheReadInputTokens: 700}},
		APIKey: &APIKey{ID: 501, GroupID: &groupID, Group: group}, User: &User{ID: 601},
		Account: &Account{ID: 701, Platform: PlatformGemini}, ForceCacheBilling: true}
	require.NoError(t, svc.RecordUsage(context.Background(), input))
	require.NotNil(t, logs.lastLog.AccountStatsCost)
	require.InDelta(t, 493*inputPrice+55*outputPrice+700*cachePrice, *logs.lastLog.AccountStatsCost, 1e-12)
}

func TestForceCacheBillingWireUsagePreserved(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, native := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("native=%t/stream=%t", native, stream), func(t *testing.T) {
				usage := `"usage":{"input_tokens":493,"output_tokens":55,"cache_read_input_tokens":700}`
				body := `{"id":"msg_fixture","type":"message","role":"assistant","model":"claude-sonnet-4","content":[],` + usage + `}`
				contentType := "application/json"
				if stream {
					body = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":" + body + "}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
					contentType = "text/event-stream"
				}
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
				resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{contentType}}, Body: io.NopCloser(strings.NewReader(body))}
				ctx := WithForceCacheBilling(context.Background())
				account := &Account{ID: 701}
				if native {
					svc := &OpenAIGatewayService{cfg: &config.Config{}}
					var got *OpenAIForwardResult
					var err error
					if stream {
						got, err = svc.handleNativeAnthropicStreamingResponse(ctx, resp, c, account, "claude-sonnet-4", "claude-sonnet-4", "claude-sonnet-4", nil, time.Now())
					} else {
						got, err = svc.handleNativeAnthropicBufferedResponse(ctx, resp, c, account, "claude-sonnet-4", "claude-sonnet-4", "claude-sonnet-4", nil, time.Now())
					}
					require.NoError(t, err)
					require.Equal(t, 1193, got.Usage.InputTokens, "OpenAI total input includes cache")
					require.Equal(t, 700, got.Usage.CacheReadInputTokens)
				} else {
					svc := &GatewayService{cfg: &config.Config{}}
					if stream {
						got, err := svc.handleStreamingResponseAnthropicAPIKeyPassthrough(ctx, resp, c, account, time.Now(), "claude-sonnet-4")
						require.NoError(t, err)
						require.Equal(t, 493, got.usage.InputTokens)
						require.Equal(t, 700, got.usage.CacheReadInputTokens)
					} else {
						got, err := svc.handleNonStreamingResponseAnthropicAPIKeyPassthrough(ctx, resp, c, account)
						require.NoError(t, err)
						require.Equal(t, 493, got.InputTokens)
						require.Equal(t, 700, got.CacheReadInputTokens)
					}
				}
				require.Contains(t, rec.Body.String(), usage, "wire usage must stay measured in both modes")
			})
		}
	}
}
