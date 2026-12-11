//go:build unit

package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

type intelligenceScheduleHistory struct {
	IntelligenceRepository
	mu     sync.Mutex
	points map[int64][]IntelligencePoint
}

func (r *intelligenceScheduleHistory) Latest(_ context.Context, _ string, id int64) (*IntelligencePoint, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	list := r.points[id]
	if len(list) == 0 {
		return nil, nil
	}
	last := list[len(list)-1]
	return &last, nil
}

func (r *intelligenceScheduleHistory) Save(_ context.Context, _ string, id int64, p IntelligencePoint) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.points[id] = append(r.points[id], p)
	return nil
}

func TestIntelligenceSlowGroupDoesNotBlockFollowingMinute(t *testing.T) {
	repo := &intelligenceScheduleHistory{points: make(map[int64][]IntelligencePoint)}
	s := NewChannelMonitorIntelligence(repo, nil, nil, nil, nil, "")
	defer s.Stop()
	groups := []IntelligenceGroup{{ID: 1}, {ID: 2}}
	round := time.Now().UTC().Truncate(time.Minute)
	slow := make(chan struct{})
	defer func() {
		select {
		case <-slow:
		default:
			close(slow)
		}
	}()
	var slowCalls int
	run := func(g IntelligenceGroup, slot time.Time) {
		ctx, cancel := context.WithCancel(s.ctx)
		defer cancel()
		s.checkGroup(ctx, g, slot, func(ctx context.Context, g IntelligenceGroup) (IntelligencePoint, bool) {
			if g.ID == 1 {
				slowCalls++
				select {
				case <-slow:
				case <-ctx.Done():
				}
			}
			return IntelligencePoint{Status: "green"}, true
		})
	}
	waitHealthy := func(want int) {
		t.Helper()
		require.Eventually(t, func() bool {
			s.groupMu.Lock()
			defer s.groupMu.Unlock()
			repo.mu.Lock()
			defer repo.mu.Unlock()
			return !s.runningGroups[2] && len(repo.points[2]) == want
		}, time.Second, time.Millisecond)
	}
	s.dispatchGroups(groups, round, run)
	waitHealthy(1)
	s.dispatchGroups(groups, round.Add(time.Minute), run)
	waitHealthy(2)
	close(slow)
	s.wg.Wait()
	require.Equal(t, 1, slowCalls)
	require.Len(t, repo.points[1], 1)
	require.Equal(t, round, repo.points[1][0].CheckedAt)
	require.Equal(t, round.Add(time.Minute), repo.points[2][1].CheckedAt)
}

func TestIntelligenceTimeoutSavedOnceForItsOriginalMinute(t *testing.T) {
	repo := &intelligenceScheduleHistory{points: make(map[int64][]IntelligencePoint)}
	s := NewChannelMonitorIntelligence(repo, nil, nil, nil, nil, "")
	defer s.Stop()
	id := IntelligenceGroup{ID: 3}
	slot := time.Now().UTC().Truncate(time.Minute)
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Millisecond)
	defer cancel()
	s.checkGroup(ctx, id, slot, func(ctx context.Context, _ IntelligenceGroup) (IntelligencePoint, bool) {
		<-ctx.Done()
		return IntelligencePoint{Status: "yellow"}, true
	})
	require.Len(t, repo.points[id.ID], 1)
	p := repo.points[id.ID][0]
	require.Equal(t, slot, p.CheckedAt)
	require.Equal(t, "red", p.Status)
	require.Equal(t, "timeout", p.Detail)
	s.checkGroup(s.ctx, id, slot, func(context.Context, IntelligenceGroup) (IntelligencePoint, bool) {
		t.Fatal("the completed slot must not be retried on restart")
		return IntelligencePoint{}, false
	})
	require.Len(t, repo.points[id.ID], 1)
}

func TestIntelligenceGroupLockHeldByAnotherWorker(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectQuery("SELECT pg_try_advisory_lock").
		WithArgs(hashAdvisoryLockID("channel-monitor-intelligence-group:9")).
		WillReturnRows(sqlmock.NewRows([]string{"held"}).AddRow(false))
	s := NewChannelMonitorIntelligence(nil, nil, nil, nil, db, "")
	defer s.Stop()
	s.checkGroup(s.ctx, IntelligenceGroup{ID: 9}, time.Now(), func(context.Context, IntelligenceGroup) (IntelligencePoint, bool) {
		t.Fatal("a second replica must skip an in-flight group")
		return IntelligencePoint{}, false
	})
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestIntelligenceDispatchRotatesAtCapacity(t *testing.T) {
	s := NewChannelMonitorIntelligence(nil, nil, nil, nil, nil, "")
	defer s.Stop()
	groups := make([]IntelligenceGroup, intelligenceConcurrency+2)
	for i := range groups {
		groups[i].ID = int64(i + 1)
	}
	started := make(chan int64, len(groups))
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	run := func(g IntelligenceGroup, _ time.Time) {
		started <- g.ID
		select {
		case <-release:
		case <-s.ctx.Done():
		}
	}
	first := time.Now().UTC().Truncate(time.Minute)
	s.dispatchGroups(groups, first, run)
	for i := 0; i < intelligenceConcurrency; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("group did not start")
		}
	}
	s.dispatchGroups(groups, first.Add(time.Minute), run)
	s.groupMu.Lock()
	count := len(s.runningGroups)
	s.groupMu.Unlock()
	require.Equal(t, intelligenceConcurrency, count)
	close(release)
	s.wg.Wait()
	s.dispatchGroups(groups, first.Add(2*time.Minute), run)
	s.wg.Wait()
	close(started)
	var second []int64
	for id := range started {
		second = append(second, id)
	}
	require.Contains(t, second, int64(intelligenceConcurrency+1))
	require.Contains(t, second, int64(intelligenceConcurrency+2))
}
