package handler

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestBalancePolicy_Boundaries(t *testing.T) {
	for _, balance := range []float64{0.99, 1.00, 1.01} {
		t.Run(fmt.Sprintf("%.2f", balance), func(t *testing.T) {
			cache := newHandlerInflightCache(balance)
			cfg := &config.Config{}
			cfg.Billing.InflightReservation = config.InflightReservationConfig{Enabled: true, TTLSeconds: 60}
			billing := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			// Deliberately stale user snapshot: the current billing balance decides.
			key := &service.APIKey{User: &service.User{ID: 1, Balance: 100}}
			estimator := &countingEstimator{cost: 0.75, priced: true}
			ctx, done, err := reserveInflightBalanceCtx(context.Background(), billing, estimator, key, nil, tokenInflightEstimate("m", nil))
			require.NoError(t, err)
			defer done()
			firstCount := cache.count()
			_, done2, err := reserveInflightBalanceCtx(context.Background(), billing, estimator, key, nil, tokenInflightEstimate("m", nil))
			defer done2()
			status, retry := http.StatusOK, 0
			code := ""
			if err != nil {
				status, code, _, retry = billingErrorDetails(err)
			}
			t.Logf("POLICY balance=%.2f first_reservations=%d second_status=%d code=%s retry_after=%d", balance, firstCount, status, code, retry)
			if balance < 1 {
				require.Equal(t, 1, firstCount)
				require.NotNil(t, service.InflightReservationFromContext(ctx))
				require.ErrorIs(t, err, service.ErrInflightBalanceUnavailable)
				require.Equal(t, http.StatusForbidden, status)
				require.Equal(t, "billing_error", code)
				require.Zero(t, retry)
			} else {
				require.Zero(t, firstCount)
				require.NoError(t, err)
				require.Nil(t, service.InflightReservationFromContext(ctx))
				require.Equal(t, 2, estimator.calls)
			}
		})
	}
}

func TestBalancePolicy_HighBalanceSkipsUnpricedReservationPolicy(t *testing.T) {
	for _, balance := range []float64{0.99, 1, 1.01} {
		t.Run(fmt.Sprintf("%.2f", balance), func(t *testing.T) {
			cache := newHandlerInflightCache(balance)
			cfg := &config.Config{}
			cfg.Billing.InflightReservation = config.InflightReservationConfig{Enabled: true, FailClosedOnUnpriced: true}
			billing := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			est := &countingEstimator{}
			_, done, err := reserveInflightBalanceCtx(context.Background(), billing, est, &service.APIKey{User: &service.User{ID: 1}}, nil, tokenInflightEstimate("unknown", nil))
			done()
			if balance < 1 {
				require.ErrorIs(t, err, service.ErrInsufficientBalance)
			} else {
				require.NoError(t, err)
				require.Equal(t, 1, est.calls)
			}
		})
	}
}

func TestBalancePolicy_RealEmptyAndRealRateLimitUnchanged(t *testing.T) {
	for _, balance := range []float64{0, -0.01} {
		cache := newHandlerInflightCache(balance)
		cfg := &config.Config{}
		cfg.Billing.InflightReservation.Enabled = true
		billing := service.NewBillingCacheService(cache, nil, nil, nil, nil, nil, cfg, nil)
		t.Cleanup(billing.Stop)
		err := billing.CheckBillingEligibility(context.Background(), &service.User{ID: 1}, nil, nil, nil, "")
		require.ErrorIs(t, err, service.ErrInsufficientBalance)
		status, code, _, retry := billingErrorDetails(err)
		require.Equal(t, 403, status)
		require.Equal(t, "billing_error", code)
		require.Zero(t, retry)
	}
	status, code, _, _ := billingErrorDetails(service.ErrUserRPMExceeded)
	require.Equal(t, 429, status)
	require.Equal(t, "rate_limit_exceeded", code)
}
