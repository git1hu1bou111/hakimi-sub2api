package service

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"
)

// Last-used is display metadata, not an authorization or billing prerequisite.
// Bound both pending work and the debounce cache; never create a goroutine per request.
const (
	apiKeyLastUsedWorkers         = 2
	apiKeyLastUsedQueueSize       = 1024
	apiKeyLastUsedCacheSize       = 16384
	apiKeyLastUsedWriteTimeout    = 2 * time.Second
	apiKeyLastUsedShutdownTimeout = 3 * time.Second
	apiKeyLastUsedRetryDelay      = 250 * time.Millisecond
	apiKeyLastUsedMaxAttempts     = 3
)

type APIKeyLastUsedWriteMetrics struct {
	Enqueued        uint64 `json:"enqueued"`
	Coalesced       uint64 `json:"coalesced"`
	Debounced       uint64 `json:"debounced"`
	Dropped         uint64 `json:"dropped"`
	Succeeded       uint64 `json:"succeeded"`
	FailedAttempts  uint64 `json:"failed_attempts"`
	Retried         uint64 `json:"retried"`
	Exhausted       uint64 `json:"exhausted"`
	Pending         int    `json:"pending"`
	QueueDepth      int    `json:"queue_depth"`
	QueueCapacity   int    `json:"queue_capacity"`
	DebounceEntries int    `json:"debounce_entries"`
	Stopped         bool   `json:"stopped"`
}

type apiKeyLastUsedWriterOptions struct {
	workers, queueSize, cacheSize, maxAttempts      int
	writeTimeout, retryDelay, minTouch, failBackoff time.Duration
}

func defaultAPIKeyLastUsedWriterOptions() apiKeyLastUsedWriterOptions {
	return apiKeyLastUsedWriterOptions{
		workers: apiKeyLastUsedWorkers, queueSize: apiKeyLastUsedQueueSize,
		cacheSize: apiKeyLastUsedCacheSize, maxAttempts: apiKeyLastUsedMaxAttempts,
		writeTimeout: apiKeyLastUsedWriteTimeout, retryDelay: apiKeyLastUsedRetryDelay,
		minTouch: apiKeyLastUsedMinTouch, failBackoff: apiKeyLastUsedFailBackoff,
	}
}

type lastUsedCooldown struct {
	keyID int64
	until time.Time
}

type apiKeyLastUsedWriter struct {
	repo     APIKeyRepository
	opts     apiKeyLastUsedWriterOptions
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	queue    chan int64
	pending  map[int64]time.Time
	cooldown map[int64]*list.Element
	order    *list.List
	stopped  bool
	metrics  APIKeyLastUsedWriteMetrics
	done     chan struct{}
}

func newAPIKeyLastUsedWriter(repo APIKeyRepository, opts apiKeyLastUsedWriterOptions) *apiKeyLastUsedWriter {
	ctx, cancel := context.WithCancel(context.Background())
	w := &apiKeyLastUsedWriter{repo: repo, opts: opts, ctx: ctx, cancel: cancel,
		queue: make(chan int64, opts.queueSize), pending: make(map[int64]time.Time),
		cooldown: make(map[int64]*list.Element), order: list.New(), done: make(chan struct{})}
	var wg sync.WaitGroup
	for i := 0; i < opts.workers; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); w.run() }()
	}
	go func() { wg.Wait(); cancel(); close(w.done) }()
	return w
}

func (w *apiKeyLastUsedWriter) submit(keyID int64, usedAt time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		w.metrics.Dropped++
		return
	}
	if previous, ok := w.pending[keyID]; ok {
		if usedAt.After(previous) {
			w.pending[keyID] = usedAt
		}
		w.metrics.Coalesced++
		return
	}
	if e := w.cooldown[keyID]; e != nil {
		if usedAt.Before(e.Value.(lastUsedCooldown).until) {
			w.metrics.Debounced++
			return
		}
		w.order.Remove(e)
		delete(w.cooldown, keyID)
	}
	w.pending[keyID] = usedAt
	select {
	case w.queue <- keyID:
		w.metrics.Enqueued++
	default:
		// Best effort: retain authorization latency, count the dropped metadata update.
		// Do not debounce this key, so its next request can enqueue it again.
		delete(w.pending, keyID)
		w.metrics.Dropped++
	}
}

func (w *apiKeyLastUsedWriter) run() {
	for keyID := range w.queue {
		if w.ctx.Err() != nil {
			w.finish(keyID, false, true)
			continue
		}
		ok := false
		for attempt := 0; attempt < w.opts.maxAttempts; attempt++ {
			if attempt > 0 {
				timer := time.NewTimer(w.opts.retryDelay * time.Duration(attempt))
				select {
				case <-timer.C:
				case <-w.ctx.Done():
					timer.Stop()
				}
				if w.ctx.Err() != nil {
					break
				}
				w.mu.Lock()
				w.metrics.Retried++
				w.mu.Unlock()
			}
			w.mu.Lock()
			usedAt := w.pending[keyID]
			w.mu.Unlock()
			ctx, cancel := context.WithTimeout(w.ctx, w.opts.writeTimeout)
			err := w.repo.UpdateLastUsed(ctx, keyID, usedAt)
			cancel()
			if err == nil {
				ok = true
				break
			}
			w.mu.Lock()
			w.metrics.FailedAttempts++
			w.mu.Unlock()
			if errors.Is(err, ErrAPIKeyNotFound) || w.ctx.Err() != nil {
				break
			}
		}
		w.finish(keyID, ok, !ok && w.ctx.Err() != nil)
	}
}

func (w *apiKeyLastUsedWriter) finish(keyID int64, succeeded, canceled bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.pending, keyID)
	if canceled {
		w.metrics.Dropped++
		return
	}
	backoff := w.opts.failBackoff
	if succeeded {
		w.metrics.Succeeded++
		backoff = w.opts.minTouch
	} else {
		w.metrics.Exhausted++
	}
	if e := w.cooldown[keyID]; e != nil {
		w.order.Remove(e)
	}
	w.cooldown[keyID] = w.order.PushBack(lastUsedCooldown{keyID: keyID, until: time.Now().Add(backoff)})
	if w.order.Len() > w.opts.cacheSize {
		e := w.order.Front()
		delete(w.cooldown, e.Value.(lastUsedCooldown).keyID)
		w.order.Remove(e)
	}
}

func (w *apiKeyLastUsedWriter) stop(ctx context.Context) error {
	w.mu.Lock()
	if !w.stopped {
		w.stopped = true
		close(w.queue)
	}
	w.mu.Unlock()
	select {
	case <-w.done:
		return nil
	case <-ctx.Done():
		w.cancel()
		return ctx.Err()
	}
}

func (w *apiKeyLastUsedWriter) snapshot() APIKeyLastUsedWriteMetrics {
	w.mu.Lock()
	defer w.mu.Unlock()
	m := w.metrics
	m.Pending = len(w.pending)
	m.QueueDepth = len(w.queue)
	m.QueueCapacity = cap(w.queue)
	m.DebounceEntries = len(w.cooldown)
	m.Stopped = w.stopped
	return m
}

// TouchLastUsed returns after a bounded, non-blocking enqueue. Database errors
// are asynchronous and counted, not returned to authorization callers. A full
// queue drops only display metadata; a future request can retry that key.
func (s *APIKeyService) TouchLastUsed(_ context.Context, keyID int64) error {
	if s == nil || keyID <= 0 || s.apiKeyRepo == nil {
		return nil
	}
	s.lastUsedMu.Lock()
	if s.lastUsedStopped {
		w := s.lastUsedWriter
		s.lastUsedMu.Unlock()
		if w != nil {
			w.mu.Lock()
			w.metrics.Dropped++
			w.mu.Unlock()
		}
		return nil
	}
	if s.lastUsedWriter == nil {
		s.lastUsedWriter = newAPIKeyLastUsedWriter(s.apiKeyRepo, defaultAPIKeyLastUsedWriterOptions())
	}
	w := s.lastUsedWriter
	s.lastUsedMu.Unlock()
	w.submit(keyID, time.Now())
	return nil
}

func (s *APIKeyService) LastUsedWriteMetrics() APIKeyLastUsedWriteMetrics {
	if s == nil {
		return APIKeyLastUsedWriteMetrics{}
	}
	s.lastUsedMu.Lock()
	w, stopped := s.lastUsedWriter, s.lastUsedStopped
	s.lastUsedMu.Unlock()
	if w == nil {
		return APIKeyLastUsedWriteMetrics{Stopped: stopped}
	}
	return w.snapshot()
}

func (s *APIKeyService) forgetLastUsed(keyID int64) {
	s.lastUsedMu.Lock()
	w := s.lastUsedWriter
	s.lastUsedMu.Unlock()
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if e := w.cooldown[keyID]; e != nil {
		delete(w.cooldown, keyID)
		w.order.Remove(e)
	}
	// In-flight updates cannot resurrect deleted rows: the repository excludes
	// tombstones and a not-found error is terminal (not retried).
}

// StopLastUsedWriter drains accepted updates for at most three seconds (or the
// caller's earlier deadline), then cancels DB calls/retry waits. Idempotent.
func (s *APIKeyService) StopLastUsedWriter(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.lastUsedMu.Lock()
	s.lastUsedStopped = true
	w := s.lastUsedWriter
	s.lastUsedMu.Unlock()
	if w == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, apiKeyLastUsedShutdownTimeout)
	defer cancel()
	return w.stop(ctx)
}
