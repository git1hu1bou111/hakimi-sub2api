package httputil

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"
)

type bodyBudgetCapture struct {
	mu       sync.Mutex
	records  []slog.Record
	onRecord func(slog.Record)
}

func (h *bodyBudgetCapture) Enabled(context.Context, slog.Level) bool { return true }
func (h *bodyBudgetCapture) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "gateway.request_body_budget_exhausted" {
		return nil
	}
	if h.onRecord != nil {
		h.onRecord(r)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}
func (h *bodyBudgetCapture) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *bodyBudgetCapture) WithGroup(string) slog.Handler      { return h }
func (h *bodyBudgetCapture) snapshot() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]slog.Record(nil), h.records...)
}
func captureBodyBudgetLogs(t *testing.T) *bodyBudgetCapture {
	t.Helper()
	old := slog.Default()
	h := &bodyBudgetCapture{}
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(old) })
	return h
}
func bodyBudgetAttrs(r slog.Record) map[string]any {
	m := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool { m[a.Key] = a.Value.Any(); return true })
	return m
}

func TestBodyBudgetExhaustionWarnIsBoundedAndSeparatesHolders(t *testing.T) {
	logs := captureBodyBudgetLogs(t)
	b := NewBodyMemoryBudget(100)
	holder, releaseHolder := WithRequestBodyMemoryBudget(context.Background(), b)
	defer releaseHolder()
	SetRequestBodyMemoryLabels(holder, "/v1/responses", 101)
	if err := ReserveRequestBodyMemory(holder, 95); err != nil {
		t.Fatal(err)
	}
	victim, releaseVictim := WithRequestBodyMemoryBudget(context.Background(), b)
	defer releaseVictim()
	SetRequestBodyMemoryLabels(victim, "/v1/messages", 88)
	reservation := victim.Value(bodyMemoryReservationKey{}).(*bodyMemoryReservation)
	logs.onRecord = func(slog.Record) {
		if !b.mu.TryLock() {
			t.Error("logging held budget mutex")
		} else {
			b.mu.Unlock()
		}
		if !reservation.mu.TryLock() {
			t.Error("logging held reservation mutex")
		} else {
			reservation.mu.Unlock()
		}
	}
	for range 20 {
		if err := ReserveRequestBodyMemory(victim, 6); !errors.Is(err, ErrRequestBodyMemoryBudget) {
			t.Fatal(err)
		}
	}
	records := logs.snapshot()
	if len(records) != 1 {
		t.Fatalf("got %d warnings for one burst", len(records))
	}
	if records[0].Level != slog.LevelWarn {
		t.Fatalf("not visible at WARN: %v", records[0].Level)
	}
	a := bodyBudgetAttrs(records[0])
	for k, want := range map[string]int64{"used_bytes": 95, "limit_bytes": 100, "requested_bytes": 6, "scope_held_bytes": 0, "active_reservations": 2, "rejected_group_id": 88} {
		if a[k] != want {
			t.Errorf("%s = %v, want %d", k, a[k], want)
		}
	}
	if a["rejected_route"] != "/v1/messages" {
		t.Error(a)
	}
	holders := a["top_holders"].([]bodyBudgetHolder)
	if len(holders) != 1 || holders[0].GroupID != 101 || holders[0].UsedBytes != 95 || holders[0].Route != "/v1/responses" {
		t.Fatalf("holder attribution: %+v", holders)
	}
	if b.exhaustions != 20 || b.used != 95 {
		t.Fatalf("rejection changed usage/count: %+v", b)
	}
	b.mu.Lock()
	b.lastExhaustionLog = time.Now().Add(-11 * time.Second)
	b.mu.Unlock()
	_ = ReserveRequestBodyMemory(victim, 6)
	records = logs.snapshot()
	if len(records) != 2 || bodyBudgetAttrs(records[1])["exhaustions_total"] != uint64(21) {
		t.Fatalf("next sample not cumulative: %+v", records)
	}
	releaseVictim()
	_ = ReserveRequestBodyMemory(victim, 6)
	if b.exhaustions != 21 {
		t.Fatal("closed reservation counted as capacity exhaustion")
	}
}

func TestBodyBudgetAttributionTransfersAndReleasesExactly(t *testing.T) {
	b := NewBodyMemoryBudget(100)
	ctx, release := WithRequestBodyMemoryBudget(context.Background(), b)
	SetRequestBodyMemoryLabels(ctx, "/v1/responses", 101)
	if err := ReserveRequestBodyMemory(ctx, 70); err != nil {
		t.Fatal(err)
	}
	// An already charged body cannot be retrospectively assigned to another group.
	SetRequestBodyMemoryLabels(ctx, "/v1/messages", 88)
	detached, releaseDetached, err := DetachRequestBodyMemory(ctx, 40)
	if err != nil {
		t.Fatal(err)
	}
	child, releaseChild := WithRequestBodyMemoryScope(ctx)
	if err := ReserveRequestBodyMemory(child, 20); err != nil {
		t.Fatal(err)
	}
	ReleaseRequestBodyMemory(child, 7)
	assertBudget := func(used, active int64) {
		t.Helper()
		b.mu.Lock()
		defer b.mu.Unlock()
		bucket := b.buckets[bodyBudgetLabel{route: "/v1/responses", groupID: 101}]
		if b.used != used || b.activeReservations != active || bucket.used != used || bucket.active != active {
			t.Fatalf("usage=%d/%d, bucket=%+v want=%d/%d", b.used, b.activeReservations, bucket, used, active)
		}
	}
	assertBudget(83, 3)
	FinishRequestBodyMemory(ctx)
	assertBudget(53, 2)
	release()
	release()
	assertBudget(53, 2)
	releaseChild()
	releaseChild()
	assertBudget(40, 1)
	if err := ReserveRequestBodyMemory(detached, 1); err != nil {
		t.Fatal(err)
	}
	assertBudget(41, 1)
	releaseDetached()
	releaseDetached()
	assertBudget(0, 0)
	closed, closeClosed := WithRequestBodyMemoryScope(ctx)
	if err := ReserveRequestBodyMemory(closed, 1); !errors.Is(err, ErrRequestBodyMemoryBudget) {
		t.Fatal(err)
	}
	closeClosed()
	assertBudget(0, 0)
}

func TestBodyBudgetAttributionDetachRollbackAndBoundedLabels(t *testing.T) {
	b := NewBodyMemoryBudget(100)
	ctx, release := WithRequestBodyMemoryBudget(context.Background(), b)
	SetRequestBodyMemoryLabels(ctx, "/v1/messages", 88)
	if err := ReserveRequestBodyMemory(ctx, 80); err != nil {
		t.Fatal(err)
	}
	if _, _, err := DetachRequestBodyMemory(ctx, 101); !errors.Is(err, ErrRequestBodyMemoryBudget) {
		t.Fatal(err)
	}
	bucket := b.buckets[bodyBudgetLabel{route: "/v1/messages", groupID: 88}]
	if b.used != 80 || bucket.used != 80 || b.activeReservations != 1 || bucket.active != 1 {
		t.Fatalf("rollback changed accounting: %+v %+v", b, bucket)
	}
	release()
	for id := int64(1); id <= 1000; id++ {
		ctx, release := WithRequestBodyMemoryBudget(context.Background(), b)
		SetRequestBodyMemoryLabels(ctx, "/v1/messages", id)
		if err := ReserveRequestBodyMemory(ctx, 1); err != nil {
			t.Fatal(err)
		}
		release()
	}
	if len(b.buckets) != maxBodyBudgetLabels {
		t.Fatalf("unbounded labels: %d", len(b.buckets))
	}
	if b.used != 0 || b.activeReservations != 0 || b.other.used != 0 || b.other.active != 0 {
		t.Fatal("overflow bucket leaked")
	}
}

func TestBodyBudgetLabelsDoNotRetainRawURLsOrCredentials(t *testing.T) {
	logs := captureBodyBudgetLogs(t)
	b := NewBodyMemoryBudget(1)
	ctx, release := WithRequestBodyMemoryBudget(context.Background(), b)
	defer release()
	SetRequestBodyMemoryLabels(ctx, "/private/sk-secret?email=private@example.com", 77)
	if err := ReserveRequestBodyMemory(ctx, 1); err != nil {
		t.Fatal(err)
	}
	_ = ReserveRequestBodyMemory(ctx, 1)
	attrs := bodyBudgetAttrs(logs.snapshot()[0])
	if attrs["rejected_route"] != "other" {
		t.Fatalf("raw path leaked: %v", attrs)
	}
	holders := attrs["top_holders"].([]bodyBudgetHolder)
	if len(holders) != 1 || holders[0].Route != "other" {
		t.Fatal(holders)
	}
	if len(attrs) != 12 {
		t.Fatalf("unexpected diagnostic fields: %v", attrs)
	}
}

func TestBodyBudgetAttributionConcurrentDetachAndCancellation(t *testing.T) {
	b := NewBodyMemoryBudget(1 << 20)
	var wg sync.WaitGroup
	for range 100 {
		ctx, cancel := context.WithCancel(context.Background())
		ctx, release := WithRequestBodyMemoryBudget(ctx, b)
		SetRequestBodyMemoryLabels(ctx, "/v1/messages", 88)
		if err := ReserveRequestBodyMemory(ctx, 20); err != nil {
			t.Fatal(err)
		}
		cancel()
		wg.Go(func() { release() })
		wg.Go(func() {
			// Cancellation can race the handler cleanup while ownership is transferred.
			if _, free, err := DetachRequestBodyMemory(ctx, 21); err == nil {
				free()
			}
		})
	}
	wg.Wait()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.used != 0 || b.activeReservations != 0 {
		t.Fatalf("global leaked: used=%d active=%d", b.used, b.activeReservations)
	}
	for label, bucket := range b.buckets {
		if bucket.used != 0 || bucket.active != 0 {
			t.Fatalf("bucket %+v leaked %+v", label, bucket)
		}
	}
}

func TestBodyBudgetLabelsAcceptRegisteredGeminiWildcard(t *testing.T) {
	b := NewBodyMemoryBudget(100)
	for _, route := range []string{"/v1beta/models/*modelAction", "/antigravity/v1beta/models/*modelAction"} {
		ctx, release := WithRequestBodyMemoryBudget(context.Background(), b)
		SetRequestBodyMemoryLabels(ctx, route, 55)
		if err := ReserveRequestBodyMemory(ctx, 10); err != nil {
			t.Fatal(err)
		}
		bucket := b.buckets[bodyBudgetLabel{route: route, groupID: 55}]
		if bucket == nil || bucket.used != 10 {
			t.Fatalf("registered route lost: %s", route)
		}
		release()
	}
}
