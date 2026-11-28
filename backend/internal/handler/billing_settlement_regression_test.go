package handler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestBillingFix_SerialWalletBypassesBackloggedUsageQueue(t *testing.T) {
	for _, route := range []string{"gateway", "openai", "gateway-mandatory", "openai-mandatory"} {
		t.Run(route, func(t *testing.T) {
			pool := newUsageRecordTestPool(t)
			blocked, started := make(chan struct{}), make(chan struct{})
			t.Cleanup(func() { close(blocked) })
			pool.Submit(func(context.Context) { close(started); <-blocked })
			<-started
			cache := newHandlerInflightCache(0.52619548)
			cfg := &config.Config{}
			cfg.Billing.InflightReservation = config.InflightReservationConfig{Enabled: true, TTLSeconds: 60}
			billing := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			user := &service.User{ID: 2364}
			gh := &GatewayHandler{usageRecordWorkerPool: pool}
			oh := &OpenAIGatewayHandler{usageRecordWorkerPool: pool}
			var completed atomic.Int32
			admitted := 0
			for i := 0; i < 7; i++ {
				res, err := billing.ReserveInflight(context.Background(), user, nil, nil, 0.087)
				if err != nil {
					break
				}
				admitted++
				parent := service.WithInflightReservation(context.Background(), res)
				task := func(ctx context.Context) {
					require.NoError(t, ctx.Err())
					cache.mu.Lock()
					cache.balance -= 0.002
					cache.mu.Unlock()
					completed.Add(1)
				}
				switch route {
				case "gateway":
					gh.submitUsageRecordTask(parent, task)
				case "openai":
					oh.submitUsageRecordTask(parent, task)
				case "gateway-mandatory":
					gh.submitMandatoryUsageRecordTask(parent, task)
				case "openai-mandatory":
					oh.submitMandatoryUsageRecordTask(parent, task)
				}
				res.HandlerDone()
			}
			require.Equal(t, 7, admitted, "serial small-wallet requests must not accumulate estimates behind unrelated usage jobs")
			require.Equal(t, int32(7), completed.Load(), "wallet settlement must complete before returning from submit")
			require.Zero(t, cache.count())
		})
	}
}

func TestBillingFix_InflightBusyIsForbiddenWithoutChangingRealExhaustion(t *testing.T) {
	cache := newHandlerInflightCache(0.5)
	cfg := &config.Config{}
	cfg.Billing.InflightReservation = config.InflightReservationConfig{Enabled: true, TTLSeconds: 60}
	billing := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	user := &service.User{ID: 99}
	first, err := billing.ReserveInflight(context.Background(), user, nil, nil, 0.45)
	require.NoError(t, err)
	defer first.HandlerDone()
	_, err = billing.ReserveInflight(context.Background(), user, nil, nil, 0.45)
	require.Error(t, err)
	require.False(t, errors.Is(err, service.ErrInsufficientBalance), "pending funds are not an exhausted wallet")
	status, code, message, retry := billingErrorDetails(err)
	require.Equal(t, 403, status)
	require.Equal(t, "billing_error", code)
	require.Contains(t, message, "reserved")
	require.Zero(t, retry)
	status, code, _, retry = billingErrorDetails(service.ErrInsufficientBalance)
	require.Equal(t, 403, status)
	require.Equal(t, "billing_error", code)
	require.Zero(t, retry)
	require.Equal(t, 1, cache.count(), "rejected requests must not create reservations")
}

func TestBillingFix_CriticalSettlementSurvivesCancellationAndPanic(t *testing.T) {
	cache := newHandlerInflightCache(0.99)
	cfg := &config.Config{}
	cfg.Billing.InflightReservation = config.InflightReservationConfig{Enabled: true, TTLSeconds: 60}
	billing := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
	t.Cleanup(billing.Stop)
	for _, panicTask := range []bool{false, true} {
		res, err := billing.ReserveInflight(context.Background(), &service.User{ID: 1}, nil, nil, .4)
		require.NoError(t, err)
		parent, cancel := context.WithCancel(service.WithInflightReservation(context.Background(), res))
		cancel()
		ran := false
		h := &OpenAIGatewayHandler{usageRecordWorkerPool: newUsageRecordTestPool(t)}
		h.submitUsageRecordTask(parent, func(ctx context.Context) {
			ran = true
			require.NoError(t, ctx.Err())
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			require.LessOrEqual(t, time.Until(deadline), 10*time.Second)
			if panicTask {
				panic("fixture")
			}
		})
		require.True(t, ran)
		res.HandlerDone()
		require.Zero(t, cache.count())
	}
}
