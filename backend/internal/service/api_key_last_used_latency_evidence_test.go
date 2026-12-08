//go:build unit

package service

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Identical synthetic slow-repository experiment runs against baseline, candidate,
// and rollback source. It does not call production or any model upstream.
type latencyEvidenceRepo struct {
	APIKeyRepository
	calls atomic.Int64
}

func (r *latencyEvidenceRepo) UpdateLastUsed(ctx context.Context, _ int64, _ time.Time) error {
	r.calls.Add(1)
	timer := time.NewTimer(200 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func TestLastUsedLatencyEvidence(t *testing.T) {
	repo := &latencyEvidenceRepo{}
	svc := &APIKeyService{apiKeyRepo: repo}
	var wg sync.WaitGroup
	start := make(chan struct{})
	latencies := make(chan time.Duration, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			at := time.Now()
			_ = svc.TouchLastUsed(context.Background(), 123)
			latencies <- time.Since(at)
		}()
	}
	close(start)
	wg.Wait()
	close(latencies)
	var max time.Duration
	for elapsed := range latencies {
		if elapsed > max {
			max = elapsed
		}
	}
	mode := "synchronous"
	if stopper, ok := any(svc).(interface{ StopLastUsedWriter(context.Context) error }); ok {
		mode = "asynchronous"
		if err := stopper.StopLastUsedWriter(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if repo.calls.Load() != 1 {
		t.Fatalf("dedup writes=%d want1", repo.calls.Load())
	}
	t.Logf("mode=%s input=20_concurrent_same_key repo_delay=200ms caller_max=%s database_writes=%d", mode, max, repo.calls.Load())
}
