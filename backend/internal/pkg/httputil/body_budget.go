package httputil

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// ErrRequestBodyMemoryBudget means this instance cannot buffer another request
// body yet. It is transient overload, not a malformed or oversized request.
var ErrRequestBodyMemoryBudget = errors.New("request body memory budget exhausted")

// RequestBodyOverloadMessage also retains the diagnostic text used in gateway logs.
const RequestBodyOverloadMessage = "网关繁忙，请稍后重试。Request body buffering capacity is exhausted; retry later"

// BodyMemoryBudget bounds buffered ingress allocations across requests. It
// counts chunks, their contiguous copy, decoded output and the decoder window;
// it is not a bound on the application's total heap or protocol conversion.
type BodyMemoryBudget struct {
	mu            sync.Mutex
	limit         int64
	used          int64
	earlyReleases uint64
	earlyBytes    uint64
	lastSample    time.Time

	// Reservations include live child scopes, even before their first allocation.
	// Keep these counters bounded and O(1); no request body or identity is retained.
	activeReservations int64
	exhaustions        uint64
	lastExhaustionLog  time.Time
	buckets            map[bodyBudgetLabel]*bodyBudgetBucket
	other              bodyBudgetBucket
}

func NewBodyMemoryBudget(limit int64) *BodyMemoryBudget {
	return &BodyMemoryBudget{limit: limit, buckets: make(map[bodyBudgetLabel]*bodyBudgetBucket)}
}

type bodyMemoryReservation struct {
	mu        sync.Mutex
	budget    *BodyMemoryBudget
	bytes     int64
	closed    bool
	startedAt time.Time
	bucket    *bodyBudgetBucket
}

type bodyMemoryReservationKey struct{}

const maxBodyBudgetLabels = 128

type bodyBudgetLabel struct {
	route   string
	groupID int64
}

type bodyBudgetBucket struct {
	label        bodyBudgetLabel
	used, active int64
}

type bodyBudgetHolder struct {
	Route              string `json:"route"`
	GroupID            int64  `json:"group_id"`
	UsedBytes          int64  `json:"used_bytes"`
	ActiveReservations int64  `json:"active_reservations"`
}

// bucketLocked keeps cardinality bounded even when groups are continually added.
// It is called with b.mu held. Buckets are stable for reservation pointers.
func (b *BodyMemoryBudget) bucketLocked(label bodyBudgetLabel) *bodyBudgetBucket {
	if bucket := b.buckets[label]; bucket != nil {
		return bucket
	}
	if len(b.buckets) >= maxBodyBudgetLabels {
		b.other.label.route = "other"
		return &b.other
	}
	bucket := &bodyBudgetBucket{label: label}
	b.buckets[label] = bucket
	return bucket
}

// SetRequestBodyMemoryLabels attributes a reservation before its first allocation.
// Pass a router pattern, never a raw URL. Only fixed known paths are retained;
// credentials, client identities and request contents are never recorded.
// The rejected request's labels describe a victim, not the source of pressure;
// top_holders in the exhaustion log identifies the actual charged groups/routes.
func SetRequestBodyMemoryLabels(ctx context.Context, route string, groupID int64) {
	r, _ := ctx.Value(bodyMemoryReservationKey{}).(*bodyMemoryReservation)
	if r == nil {
		return
	}
	switch route {
	case "/v1/responses", "/responses", "/backend-api/codex/responses",
		"/v1/messages", "/messages", "/v1/messages/count_tokens", "/messages/count_tokens",
		"/v1/chat/completions", "/chat/completions", "/v1/completions",
		"/v1/images/generations", "/v1/images/edits", "/v1/embeddings",
		"/v1beta/models/:modelAction", "/v1/models/:modelAction",
		"/v1beta/models/*modelAction", "/v1/models/*modelAction",
		"/antigravity/v1/messages", "/antigravity/v1beta/models/:modelAction",
		"/antigravity/v1beta/models/*modelAction":
	default:
		route = "other"
	}
	if groupID < 0 {
		groupID = 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.bytes != 0 {
		return
	}
	b := r.budget
	b.mu.Lock()
	defer b.mu.Unlock()
	r.bucket.active--
	r.bucket = b.bucketLocked(bodyBudgetLabel{route: route, groupID: groupID})
	r.bucket.active++
}

func (b *BodyMemoryBudget) topHoldersLocked() []bodyBudgetHolder {
	holders := make([]bodyBudgetHolder, 0, len(b.buckets)+1)
	add := func(bucket *bodyBudgetBucket) {
		if bucket.used > 0 {
			holders = append(holders, bodyBudgetHolder{Route: bucket.label.route,
				GroupID: bucket.label.groupID, UsedBytes: bucket.used, ActiveReservations: bucket.active})
		}
	}
	for _, bucket := range b.buckets {
		add(bucket)
	}
	add(&b.other)
	sort.Slice(holders, func(i, j int) bool {
		if holders[i].UsedBytes != holders[j].UsedBytes {
			return holders[i].UsedBytes > holders[j].UsedBytes
		}
		if holders[i].GroupID != holders[j].GroupID {
			return holders[i].GroupID < holders[j].GroupID
		}
		return holders[i].Route < holders[j].Route
	})
	return holders[:min(len(holders), 5)]
}

// WithRequestBodyMemoryBudget retains final body reservations until the HTTP
// handler returns or explicitly finishes using its input, including any retries.
// Read/decode/normalize helpers release temporary allocations when no longer
// owned. No goroutines or wait queue are created on exhaustion.
func WithRequestBodyMemoryBudget(ctx context.Context, budget *BodyMemoryBudget) (context.Context, func()) {
	if budget == nil || budget.limit <= 0 || ctx.Value(bodyMemoryReservationKey{}) != nil {
		return ctx, func() {}
	}
	budget.mu.Lock()
	budget.activeReservations++
	bucket := budget.bucketLocked(bodyBudgetLabel{})
	bucket.active++
	budget.mu.Unlock()
	r := &bodyMemoryReservation{budget: budget, startedAt: time.Now(), bucket: bucket}
	return context.WithValue(ctx, bodyMemoryReservationKey{}, r), r.release
}

// FinishRequestBodyMemory gives back this reservation after the last consumer
// has dropped the request body. Child scopes retain their own reservations.
// The middleware's deferred cleanup remains safe after an early finish.
func FinishRequestBodyMemory(ctx context.Context) {
	r, _ := ctx.Value(bodyMemoryReservationKey{}).(*bodyMemoryReservation)
	if r == nil {
		return
	}
	n := r.returnBytes()
	if n == 0 {
		return
	}

	// Sample once a minute per instance, independent of the number of streams.
	b := r.budget
	b.mu.Lock()
	b.earlyReleases++
	b.earlyBytes += uint64(n)
	if time.Since(b.lastSample) < time.Minute {
		b.mu.Unlock()
		return
	}
	b.lastSample = time.Now()
	used, limit, releases, freed := b.used, b.limit, b.earlyReleases, b.earlyBytes
	b.mu.Unlock()
	slog.Info("gateway.request_body_budget_sample", "used_bytes", used, "limit_bytes", limit,
		"early_releases_total", releases, "early_bytes_total", freed)
}

// WithRequestBodyMemoryScope opens a nested reservation on the request's budget
// for representations that die before the handler returns, such as one upstream
// attempt's rewritten body. Release returns only the scope's bytes and is
// idempotent. Without a request budget in ctx it is a no-op; a scope opened after
// the request released its budget rejects every reservation.
func WithRequestBodyMemoryScope(ctx context.Context) (context.Context, func()) {
	parent, _ := ctx.Value(bodyMemoryReservationKey{}).(*bodyMemoryReservation)
	if parent == nil {
		return ctx, func() {}
	}
	parent.mu.Lock()
	closed := parent.closed
	bucket := parent.bucket
	r := &bodyMemoryReservation{budget: parent.budget, closed: closed, startedAt: time.Now(), bucket: bucket}
	if !closed {
		parent.budget.mu.Lock()
		parent.budget.activeReservations++
		bucket.active++
		parent.budget.mu.Unlock()
	}
	parent.mu.Unlock()
	return context.WithValue(ctx, bodyMemoryReservationKey{}, r), r.release
}

// DetachRequestBodyMemory opens a reservation on the request's budget for work
// that keeps request-derived buffers after the handler returns, such as an
// accepted asynchronous task. It takes over up to n bytes the request already
// holds for the retained body and reserves only the remainder, so the body is
// never charged twice; reservations made through the returned ctx accumulate on
// it. The handler's release does not affect it, so the caller owns release and
// must call it when the work ends. Without a request budget in ctx it is a no-op.
func DetachRequestBodyMemory(ctx context.Context, n int64) (context.Context, func(), error) {
	parent, _ := ctx.Value(bodyMemoryReservationKey{}).(*bodyMemoryReservation)
	if parent == nil {
		return ctx, func() {}, nil
	}
	detached, release := WithRequestBodyMemoryScope(ctx)
	r, _ := detached.Value(bodyMemoryReservationKey{}).(*bodyMemoryReservation)
	parent.mu.Lock()
	r.mu.Lock()
	moved := int64(0)
	if !parent.closed && !r.closed {
		moved = min(max(n, 0), parent.bytes)
		parent.bytes -= moved
		r.bytes += moved
		parent.budget.mu.Lock()
		parent.bucket.used -= moved
		r.bucket.used += moved
		parent.budget.mu.Unlock()
	}
	r.mu.Unlock()
	parent.mu.Unlock()
	if err := reserveRequestBodyMemory(detached, n-moved); err != nil {
		// Hand the body back: the handler still owns it until it returns.
		parent.mu.Lock()
		r.mu.Lock()
		r.bytes -= moved
		parent.budget.mu.Lock()
		r.bucket.used -= moved
		if parent.closed {
			parent.budget.used -= moved
		} else {
			parent.bytes += moved
			parent.bucket.used += moved
		}
		parent.budget.mu.Unlock()
		r.mu.Unlock()
		parent.mu.Unlock()
		release()
		return ctx, func() {}, err
	}
	return detached, release, nil
}

func (r *bodyMemoryReservation) release() { r.returnBytes() }

func (r *bodyMemoryReservation) returnBytes() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0
	}
	r.closed = true
	r.budget.mu.Lock()
	r.budget.used -= r.bytes
	r.budget.activeReservations--
	r.bucket.used -= r.bytes
	r.bucket.active--
	r.budget.mu.Unlock()
	n := r.bytes
	r.bytes = 0
	return n
}

// ReserveRequestBodyMemory reserves n bytes before allocating another buffered
// representation of the request body. The reservation shares the ingress budget
// and is retained until the release function of the handler, or of the innermost
// WithRequestBodyMemoryScope in ctx, runs. Without a budget in
// ctx it is a no-op. Callers must propagate exhaustion instead of allocating
// through an unbudgeted fallback. Unlike ingress reads, it ignores ctx
// cancellation: callers that keep working after a client disconnect own that
// policy.
func ReserveRequestBodyMemory(ctx context.Context, n int64) error {
	return reserveBodyMemory(ctx, n)
}

func reserveRequestBodyMemory(ctx context.Context, n int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return reserveBodyMemory(ctx, n)
}

// logBodyBudgetExhaustion runs after both reservation and budget locks are released.
// It remains visible when production logging is WARN and emits at most once per
// ten seconds per process budget, regardless of the number of rejected requests.
func logBodyBudgetExhaustion(snapshot bodyBudgetExhaustion) {
	slog.Warn("gateway.request_body_budget_exhausted",
		"used_bytes", snapshot.used, "limit_bytes", snapshot.limit,
		"requested_bytes", snapshot.requested, "scope_held_bytes", snapshot.held,
		"scope_age_ms", snapshot.age.Milliseconds(),
		"active_reservations", snapshot.active,
		"exhaustions_total", snapshot.exhaustions,
		"early_releases_total", snapshot.earlyReleases,
		"early_bytes_total", snapshot.earlyBytes,
		"rejected_route", snapshot.rejected.route, "rejected_group_id", snapshot.rejected.groupID,
		"top_holders", snapshot.top)
}

type bodyBudgetExhaustion struct {
	used, limit, requested, held, active   int64
	age                                    time.Duration
	exhaustions, earlyReleases, earlyBytes uint64
	rejected                               bodyBudgetLabel
	top                                    []bodyBudgetHolder
}

func reserveBodyMemory(ctx context.Context, n int64) error {
	r, _ := ctx.Value(bodyMemoryReservationKey{}).(*bodyMemoryReservation)
	if r == nil || n <= 0 {
		return nil
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		// A closed scope is a lifecycle error, not evidence that capacity is full.
		return ErrRequestBodyMemoryBudget
	}
	b := r.budget
	b.mu.Lock()
	if n > b.limit-b.used {
		b.exhaustions++
		now := time.Now()
		shouldLog := b.lastExhaustionLog.IsZero() || now.Sub(b.lastExhaustionLog) >= 10*time.Second
		var snapshot bodyBudgetExhaustion
		if shouldLog {
			b.lastExhaustionLog = now
			snapshot = bodyBudgetExhaustion{
				used: b.used, limit: b.limit, requested: n, held: r.bytes,
				active: b.activeReservations, age: now.Sub(r.startedAt),
				exhaustions: b.exhaustions, earlyReleases: b.earlyReleases,
				earlyBytes: b.earlyBytes, rejected: r.bucket.label, top: b.topHoldersLocked(),
			}
		}
		b.mu.Unlock()
		r.mu.Unlock()
		if shouldLog {
			logBodyBudgetExhaustion(snapshot)
		}
		return ErrRequestBodyMemoryBudget
	}
	b.used += n
	r.bucket.used += n
	r.bytes += n
	b.mu.Unlock()
	r.mu.Unlock()
	return nil
}

// ReleaseRequestBodyMemory returns up to n bytes previously reserved through ctx,
// for a representation that was never allocated or came out smaller than its
// reservation. It never refunds another request's or scope's bytes.
func ReleaseRequestBodyMemory(ctx context.Context, n int64) {
	releaseRequestBodyMemory(ctx, n)
}

// releaseRequestBodyMemory refunds storage that a helper no longer owns. Each
// allocation must be released once, or left for the handler's final cleanup.
// Cleanup may race with a cancelled read, so a closed reservation is a no-op.
func releaseRequestBodyMemory(ctx context.Context, n int64) {
	r, _ := ctx.Value(bodyMemoryReservationKey{}).(*bodyMemoryReservation)
	if r == nil || n <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	n = min(n, r.bytes)
	r.budget.mu.Lock()
	r.budget.used -= n
	r.bucket.used -= n
	r.budget.mu.Unlock()
	r.bytes -= n
}
