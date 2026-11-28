package repository

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestBalanceThreshold_CurrentBalanceAndExistingHolds(t *testing.T) {
	_, cache, svc := newInflightTestEnv(t, true, 60)
	ctx := context.Background()
	user := &service.User{ID: 84001, Balance: 100} // stale authentication snapshot
	require.NoError(t, cache.SetUserBalance(ctx, user.ID, 0.99))
	first, err := svc.ReserveInflight(ctx, user, nil, nil, 0.75)
	require.NoError(t, err)
	require.NotNil(t, first)
	defer first.HandlerDone()
	_, err = svc.ReserveInflight(ctx, user, nil, nil, 0.75)
	require.ErrorIs(t, err, service.ErrInflightBalanceUnavailable)

	// Recharge to exactly one: neither the old hold nor stale User.Balance may
	// keep blocking; do not delete somebody else's unfinished reservation.
	require.NoError(t, cache.SetUserBalance(ctx, user.ID, 1))
	res, err := svc.ReserveInflight(ctx, user, nil, nil, 10)
	require.NoError(t, err)
	require.Nil(t, res)
	require.Equal(t, int64(1), inflightCount(t, cache, user.ID))
	first.HandlerDone()
	require.Zero(t, inflightCount(t, cache, user.ID))

	// Normal post-usage debit is retained and crossing below one re-enables the
	// policy for the next request. No charge is created by reservation itself.
	require.NoError(t, cache.DeductUserBalance(ctx, user.ID, 0.01))
	res, err = svc.ReserveInflight(ctx, user, nil, nil, 0.75)
	require.NoError(t, err)
	require.NotNil(t, res)
	defer res.HandlerDone()
	_, err = svc.ReserveInflight(ctx, user, nil, nil, 0.75)
	require.ErrorIs(t, err, service.ErrInflightBalanceUnavailable)
	balance, err := cache.GetUserBalance(ctx, user.ID)
	require.NoError(t, err)
	require.InDelta(t, 0.99, balance, 1e-12)
}

func TestBalanceThreshold_HighBalanceConcurrentRequestsCreateNoHolds(t *testing.T) {
	for _, balance := range []float64{1, 1.01, 10} {
		t.Run(fmt.Sprint(balance), func(t *testing.T) {
			_, cache, svc := newInflightTestEnv(t, true, 60)
			ctx := context.Background()
			user := &service.User{ID: 84002, Balance: 0.01}
			require.NoError(t, cache.SetUserBalance(ctx, user.ID, balance))
			var wg sync.WaitGroup
			for i := 0; i < 20; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					res, err := svc.ReserveInflight(ctx, user, nil, nil, 10)
					if err != nil || res != nil {
						t.Errorf("unexpected reservation: handle=%v error=%v", res != nil, err)
					}
					res.HandlerDone()
				}()
			}
			wg.Wait()
			require.Zero(t, inflightCount(t, cache, user.ID))
			actual, err := cache.GetUserBalance(ctx, user.ID)
			require.NoError(t, err)
			require.Equal(t, balance, actual)
		})
	}
}
