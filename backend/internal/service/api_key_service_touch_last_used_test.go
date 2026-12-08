//go:build unit

package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type asyncLastUsedRepo struct {
	APIKeyRepository
	calls       atomic.Int64
	inflight    atomic.Int64
	maxInflight atomic.Int64
	write       func(context.Context, int64, time.Time, int64) error
}

func (r *asyncLastUsedRepo) UpdateLastUsed(ctx context.Context, id int64, at time.Time) error {
	n := r.calls.Add(1)
	inflight := r.inflight.Add(1)
	defer r.inflight.Add(-1)
	for old := r.maxInflight.Load(); inflight > old; old = r.maxInflight.Load() {
		if r.maxInflight.CompareAndSwap(old, inflight) {
			break
		}
	}
	if r.write != nil {
		return r.write(ctx, id, at, n)
	}
	return nil
}
func newAsyncLastUsedTestService(t *testing.T, repo *asyncLastUsedRepo, change func(*apiKeyLastUsedWriterOptions)) *APIKeyService {
	t.Helper()
	opts := defaultAPIKeyLastUsedWriterOptions()
	opts.retryDelay = time.Millisecond
	opts.writeTimeout = 50 * time.Millisecond
	if change != nil {
		change(&opts)
	}
	s := &APIKeyService{apiKeyRepo: repo, lastUsedWriter: newAPIKeyLastUsedWriter(repo, opts)}
	t.Cleanup(func() { require.NoError(t, s.StopLastUsedWriter(context.Background())) })
	return s
}
func waitLastUsedIdle(t *testing.T, s *APIKeyService) {
	t.Helper()
	require.Eventually(t, func() bool { return s.LastUsedWriteMetrics().Pending == 0 }, time.Second, time.Millisecond)
}

func TestAPIKeyService_TouchLastUsed_InvalidKeyID(t *testing.T) {
	r := &asyncLastUsedRepo{}
	s := &APIKeyService{apiKeyRepo: r}
	require.NoError(t, s.TouchLastUsed(context.Background(), 0))
	require.NoError(t, s.TouchLastUsed(context.Background(), -1))
	require.Zero(t, r.calls.Load())
	require.Nil(t, s.lastUsedWriter)
}
func TestAPIKeyService_TouchLastUsed_FirstTouchSucceeds(t *testing.T) {
	r := &asyncLastUsedRepo{}
	s := newAsyncLastUsedTestService(t, r, nil)
	require.NoError(t, s.TouchLastUsed(context.Background(), 123))
	waitLastUsedIdle(t, s)
	require.EqualValues(t, 1, r.calls.Load())
	require.EqualValues(t, 1, s.LastUsedWriteMetrics().Succeeded)
}
func TestAPIKeyService_TouchLastUsed_DebouncedWithinWindow(t *testing.T) {
	r := &asyncLastUsedRepo{}
	s := newAsyncLastUsedTestService(t, r, nil)
	require.NoError(t, s.TouchLastUsed(context.Background(), 123))
	waitLastUsedIdle(t, s)
	for i := 0; i < 100; i++ {
		require.NoError(t, s.TouchLastUsed(context.Background(), 123))
	}
	require.EqualValues(t, 1, r.calls.Load())
	require.EqualValues(t, 100, s.LastUsedWriteMetrics().Debounced)
}
func TestAPIKeyService_TouchLastUsed_ExpiredDebounceTouchesAgain(t *testing.T) {
	r := &asyncLastUsedRepo{}
	s := newAsyncLastUsedTestService(t, r, nil)
	require.NoError(t, s.TouchLastUsed(context.Background(), 123))
	waitLastUsedIdle(t, s)
	w := s.lastUsedWriter
	w.mu.Lock()
	e := w.cooldown[123]
	e.Value = lastUsedCooldown{123, time.Now().Add(-time.Second)}
	w.mu.Unlock()
	require.NoError(t, s.TouchLastUsed(context.Background(), 123))
	waitLastUsedIdle(t, s)
	require.EqualValues(t, 2, r.calls.Load())
}
func TestAPIKeyService_TouchLastUsed_RepoErrorRetriedAndDebounced(t *testing.T) {
	r := &asyncLastUsedRepo{write: func(context.Context, int64, time.Time, int64) error { return errors.New("synthetic failure") }}
	s := newAsyncLastUsedTestService(t, r, nil)
	require.NoError(t, s.TouchLastUsed(context.Background(), 123))
	waitLastUsedIdle(t, s)
	m := s.LastUsedWriteMetrics()
	require.EqualValues(t, 3, m.FailedAttempts)
	require.EqualValues(t, 2, m.Retried)
	require.EqualValues(t, 1, m.Exhausted)
	require.NoError(t, s.TouchLastUsed(context.Background(), 123))
	require.EqualValues(t, 3, r.calls.Load())
	require.EqualValues(t, 1, s.LastUsedWriteMetrics().Debounced)
}
func TestAPIKeyService_TouchLastUsed_RetryRecovers(t *testing.T) {
	r := &asyncLastUsedRepo{write: func(_ context.Context, _ int64, _ time.Time, n int64) error {
		if n < 3 {
			return errors.New("transient")
		}
		return nil
	}}
	s := newAsyncLastUsedTestService(t, r, nil)
	require.NoError(t, s.TouchLastUsed(context.Background(), 5))
	waitLastUsedIdle(t, s)
	m := s.LastUsedWriteMetrics()
	require.EqualValues(t, 1, m.Succeeded)
	require.EqualValues(t, 2, m.Retried)
	require.Zero(t, m.Exhausted)
}
func TestAPIKeyService_TouchLastUsed_NotFoundNotRetried(t *testing.T) {
	r := &asyncLastUsedRepo{write: func(context.Context, int64, time.Time, int64) error { return ErrAPIKeyNotFound }}
	s := newAsyncLastUsedTestService(t, r, nil)
	require.NoError(t, s.TouchLastUsed(context.Background(), 5))
	waitLastUsedIdle(t, s)
	require.EqualValues(t, 1, r.calls.Load())
	require.Zero(t, s.LastUsedWriteMetrics().Retried)
}
func TestAPIKeyService_TouchLastUsed_TimeoutAndCallerCancellation(t *testing.T) {
	r := &asyncLastUsedRepo{write: func(ctx context.Context, _ int64, _ time.Time, _ int64) error { <-ctx.Done(); return ctx.Err() }}
	s := newAsyncLastUsedTestService(t, r, func(o *apiKeyLastUsedWriterOptions) { o.writeTimeout = 10 * time.Millisecond })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, s.TouchLastUsed(ctx, 5))
	waitLastUsedIdle(t, s)
	require.EqualValues(t, 3, r.calls.Load())
	require.EqualValues(t, 1, s.LastUsedWriteMetrics().Exhausted)
}
func TestAPIKeyService_TouchLastUsed_SlowDBDoesNotBlockAndCoalesces(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	r := &asyncLastUsedRepo{write: func(ctx context.Context, _ int64, _ time.Time, _ int64) error {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-gate:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	s := newAsyncLastUsedTestService(t, r, func(o *apiKeyLastUsedWriterOptions) { o.writeTimeout = time.Second })
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})
	returned := make(chan struct{})
	go func() { _ = s.TouchLastUsed(context.Background(), 5); close(returned) }()
	select {
	case <-returned:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("slow DB blocked auth caller")
	}
	<-started
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = s.TouchLastUsed(context.Background(), 5) }()
	}
	wg.Wait()
	require.EqualValues(t, 1, r.calls.Load())
	require.EqualValues(t, 100, s.LastUsedWriteMetrics().Coalesced)
	close(gate)
	waitLastUsedIdle(t, s)
}
func TestAPIKeyService_TouchLastUsed_QueueFullAndBoundedWorkers(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	r := &asyncLastUsedRepo{write: func(ctx context.Context, _ int64, _ time.Time, _ int64) error {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-gate:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	s := newAsyncLastUsedTestService(t, r, func(o *apiKeyLastUsedWriterOptions) { o.workers = 1; o.queueSize = 2; o.writeTimeout = time.Second })
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})
	_ = s.TouchLastUsed(context.Background(), 1)
	<-started
	_ = s.TouchLastUsed(context.Background(), 2)
	_ = s.TouchLastUsed(context.Background(), 3)
	start := time.Now()
	for i := int64(4); i < 104; i++ {
		_ = s.TouchLastUsed(context.Background(), i)
	}
	require.Less(t, time.Since(start), 100*time.Millisecond)
	m := s.LastUsedWriteMetrics()
	require.Equal(t, 3, m.Pending)
	require.Equal(t, 2, m.QueueDepth)
	require.EqualValues(t, 100, m.Dropped)
	close(gate)
	waitLastUsedIdle(t, s)
	require.EqualValues(t, 1, r.maxInflight.Load())
	_ = s.TouchLastUsed(context.Background(), 4)
	waitLastUsedIdle(t, s)
	require.EqualValues(t, 4, r.calls.Load())
}
func TestAPIKeyService_TouchLastUsed_BoundedDebounceCache(t *testing.T) {
	r := &asyncLastUsedRepo{}
	s := newAsyncLastUsedTestService(t, r, func(o *apiKeyLastUsedWriterOptions) { o.cacheSize = 2 })
	for i := int64(1); i <= 10; i++ {
		_ = s.TouchLastUsed(context.Background(), i)
		waitLastUsedIdle(t, s)
	}
	require.Equal(t, 2, s.LastUsedWriteMetrics().DebounceEntries)
}
func TestAPIKeyService_TouchLastUsed_StopDrainsAndRejects(t *testing.T) {
	r := &asyncLastUsedRepo{}
	s := newAsyncLastUsedTestService(t, r, nil)
	for i := int64(1); i <= 20; i++ {
		_ = s.TouchLastUsed(context.Background(), i)
	}
	require.NoError(t, s.StopLastUsedWriter(context.Background()))
	require.NoError(t, s.StopLastUsedWriter(context.Background()))
	require.EqualValues(t, 20, r.calls.Load())
	require.Zero(t, s.LastUsedWriteMetrics().Pending)
	_ = s.TouchLastUsed(context.Background(), 21)
	require.EqualValues(t, 20, r.calls.Load())
	require.EqualValues(t, 1, s.LastUsedWriteMetrics().Dropped)
}
func TestAPIKeyService_TouchLastUsed_StopDeadlineCancelsDB(t *testing.T) {
	started := make(chan struct{}, 1)
	r := &asyncLastUsedRepo{write: func(ctx context.Context, _ int64, _ time.Time, _ int64) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	}}
	s := newAsyncLastUsedTestService(t, r, func(o *apiKeyLastUsedWriterOptions) { o.writeTimeout = time.Hour })
	_ = s.TouchLastUsed(context.Background(), 1)
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	require.ErrorIs(t, s.StopLastUsedWriter(ctx), context.DeadlineExceeded)
	require.Less(t, time.Since(start), 200*time.Millisecond)
	require.Eventually(t, func() bool { return r.inflight.Load() == 0 }, time.Second, time.Millisecond)
	require.NoError(t, s.StopLastUsedWriter(context.Background()))
	require.Zero(t, s.LastUsedWriteMetrics().Pending)
}
func TestAPIKeyService_TouchLastUsed_ConcurrentStopAndLazyStart(t *testing.T) {
	r := &asyncLastUsedRepo{}
	s := &APIKeyService{apiKeyRepo: r}
	var wg sync.WaitGroup
	for i := int64(1); i <= 100; i++ {
		wg.Add(1)
		go func(k int64) { defer wg.Done(); _ = s.TouchLastUsed(context.Background(), k) }(i)
	}
	wg.Add(1)
	go func() { defer wg.Done(); _ = s.StopLastUsedWriter(context.Background()) }()
	wg.Wait()
	require.NoError(t, s.StopLastUsedWriter(context.Background()))
	require.True(t, s.LastUsedWriteMetrics().Stopped)
	require.LessOrEqual(t, r.maxInflight.Load(), int64(apiKeyLastUsedWorkers))
}
func TestAPIKeyService_TouchLastUsed_StopBeforeFirstUse(t *testing.T) {
	r := &asyncLastUsedRepo{}
	s := &APIKeyService{apiKeyRepo: r}
	require.NoError(t, s.StopLastUsedWriter(context.Background()))
	_ = s.TouchLastUsed(context.Background(), 1)
	require.Nil(t, s.lastUsedWriter)
	require.Zero(t, r.calls.Load())
}

func TestAPIKeyService_TouchLastUsed_QueuedCoalescingKeepsNewestTimestamp(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	written := make(chan time.Time, 1)
	r := &asyncLastUsedRepo{write: func(ctx context.Context, id int64, at time.Time, _ int64) error {
		if id == 1 {
			started <- struct{}{}
			select {
			case <-gate:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		written <- at
		return nil
	}}
	s := newAsyncLastUsedTestService(t, r, func(o *apiKeyLastUsedWriterOptions) { o.workers = 1; o.writeTimeout = time.Second })
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})
	_ = s.TouchLastUsed(context.Background(), 1)
	<-started
	older := time.Now().Add(-time.Second)
	newer := older.Add(time.Millisecond)
	s.lastUsedWriter.submit(2, older)
	s.lastUsedWriter.submit(2, newer)
	s.lastUsedWriter.submit(2, older)
	close(gate)
	waitLastUsedIdle(t, s)
	require.Equal(t, newer, <-written)
}

func TestAPIKeyService_TouchLastUsed_FailedKeyCanRetryAfterBackoff(t *testing.T) {
	r := &asyncLastUsedRepo{write: func(_ context.Context, _ int64, _ time.Time, n int64) error {
		if n <= 3 {
			return errors.New("transient")
		}
		return nil
	}}
	s := newAsyncLastUsedTestService(t, r, nil)
	_ = s.TouchLastUsed(context.Background(), 5)
	waitLastUsedIdle(t, s)
	w := s.lastUsedWriter
	w.mu.Lock()
	w.cooldown[5].Value = lastUsedCooldown{5, time.Now().Add(-time.Second)}
	w.mu.Unlock()
	_ = s.TouchLastUsed(context.Background(), 5)
	waitLastUsedIdle(t, s)
	require.EqualValues(t, 4, r.calls.Load())
	require.EqualValues(t, 1, s.LastUsedWriteMetrics().Succeeded)
}

func TestAPIKeyService_TouchLastUsed_StopBoundedWithUncooperativeRepo(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	r := &asyncLastUsedRepo{write: func(context.Context, int64, time.Time, int64) error { started <- struct{}{}; <-gate; return nil }}
	s := newAsyncLastUsedTestService(t, r, nil)
	t.Cleanup(func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	})
	_ = s.TouchLastUsed(context.Background(), 1)
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	require.ErrorIs(t, s.StopLastUsedWriter(ctx), context.DeadlineExceeded)
	require.Less(t, time.Since(start), 200*time.Millisecond)
	close(gate)
	waitLastUsedIdle(t, s)
	require.NoError(t, s.StopLastUsedWriter(context.Background()))
}
