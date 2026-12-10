package service

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/lib/pq"
)

// Select only IDs and flags before hydrating the bounded page. An account can
// belong to several groups; its independent switch and all displayed channels
// still produce a single job. Rotate past unsupported accounts as well.
const intelligenceCandidateSQL = `SELECT a.id,bool_or(g.account_intelligence_enabled)
 FROM account_groups ag JOIN groups g ON g.id=ag.group_id
 JOIN accounts a ON a.id=ag.account_id
 WHERE g.deleted_at IS NULL AND g.platform='openai' AND g.status='active'
 AND (g.account_intelligence_enabled OR g.id=ANY($1))
 AND a.deleted_at IS NULL AND a.platform='openai' AND a.status='active'
 GROUP BY a.id ORDER BY (a.id<=$2),a.id LIMIT $3`

func (s *ChannelMonitorIntelligence) tickAccounts() {
	if s.db == nil || s.settings == nil || s.accountTest == nil || s.accountTest.accountRepo == nil || s.accountTest.openaiGatewayService == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if !s.settings.GetChannelMonitorRuntime(ctx).PassiveAggregationAllowed() {
		return
	}
	s.accountMu.Lock()
	free := accountIntelligenceConcurrency - len(s.runningAccounts)
	s.accountMu.Unlock()
	if free <= 0 {
		return
	}
	groups, err := s.monitoredGroups(ctx)
	if err != nil {
		slog.Warn("account intelligence: channel scope unavailable")
		groups = nil
	}
	channels := make([]int64, 0, len(groups))
	for _, g := range groups {
		channels = append(channels, g.ID)
	}
	rows, err := s.db.QueryContext(ctx, intelligenceCandidateSQL, pq.Array(channels), s.accountCursor, 4*accountIntelligenceConcurrency)
	if err != nil {
		slog.Warn("account intelligence: select failed")
		return
	}
	gateway := s.accountTest.openaiGatewayService
	privacy := make(map[int64]context.Context, len(channels))
	for _, groupID := range channels {
		privacy[groupID] = gateway.withOpenAIGroupPrivacyRequirement(ctx, &groupID)
	}
	var ids []int64
	both := make(map[int64]bool)
	for rows.Next() {
		var id int64
		var all bool
		if err = rows.Scan(&id, &all); err != nil {
			break
		}
		ids = append(ids, id)
		both[id] = all
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil || len(ids) == 0 {
		return
	}
	accounts, err := s.accountTest.accountRepo.GetByIDs(ctx, ids)
	if err != nil {
		slog.Warn("account intelligence: load candidates failed")
		return
	}
	byID := make(map[int64]*Account, len(accounts))
	for _, a := range accounts {
		if a != nil {
			byID[a.ID] = a
		}
	}
	for _, id := range ids {
		s.accountCursor = id
		a := byID[id]
		if a == nil || a.Platform != PlatformOpenAI || !a.IsActive() {
			continue
		}
		models := IntelligenceModels
		if !both[id] {
			models = IntelligenceModels[:1]
			eligible := false
			for _, g := range channels {
				if gateway.eligibleIntelligenceMember(privacy[g], a, g) {
					eligible = true
					break
				}
			}
			if !eligible {
				continue
			}
		}
		var supported []string
		for _, m := range models {
			if a.IsModelSupported(m) {
				supported = append(supported, m)
			}
		}
		if len(supported) == 0 {
			continue
		}
		s.accountMu.Lock()
		if s.runningAccounts[id] {
			s.accountMu.Unlock()
			continue
		}
		s.runningAccounts[id] = true
		s.accountMu.Unlock()
		s.wg.Add(1)
		go func(account *Account, models []string, channelOnly bool) {
			defer s.wg.Done()
			defer func() { s.accountMu.Lock(); delete(s.runningAccounts, account.ID); s.accountMu.Unlock() }()
			s.sampleAccount(account, models, channelOnly)
		}(a, supported, !both[id])
		free--
		if free == 0 {
			break
		}
	}
}

func (s *ChannelMonitorIntelligence) sampleAccount(account *Account, models []string, channelOnly bool) {
	ctx, cancel := context.WithTimeout(s.ctx, IntelligenceProbeBudget+10*time.Second)
	defer cancel()
	release, ok := tryAcquireSingletonLeaderLock(ctx, nil, s.db, "channel-monitor-account-intelligence:"+strconv.FormatInt(account.ID, 10), s.owner, IntelligenceProbeBudget+20*time.Second)
	if !ok {
		return
	}
	defer release()
	// A second instance can acquire the lock after the first already finished.
	// The model-specific check under that lock prevents a second paid request.
	minute := time.Now().UTC().Truncate(IntelligenceInterval)
	var pending sync.WaitGroup
	for _, model := range models {
		var recent bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_monitor_account_intelligence_history WHERE account_id=$1 AND model=$2 AND checked_at>=$3)`, account.ID, model, minute).Scan(&recent)
		if err != nil || recent {
			continue
		}
		pending.Add(1)
		go func(model string) {
			defer pending.Done()
			if channelOnly && s.accountTest.openaiGatewayService.concurrencyService != nil {
				slot, err := s.accountTest.openaiGatewayService.concurrencyService.AcquireAccountSlot(ctx, account.ID, account.Concurrency)
				if err != nil || slot == nil || !slot.Acquired {
					return
				}
				defer slot.ReleaseFunc()
			}
			point := intelligenceRetry(ctx, intelligenceRetryPolicy{attempts: IntelligenceMaxAttempts, timeout: IntelligenceTimeout, budget: IntelligenceProbeBudget, backoff: time.Second}, func(attempt context.Context) (IntelligencePoint, time.Duration) {
				return s.probeAccountWithKeyOnce(attempt, account, nil, model)
			})
			if s.ctx.Err() != nil {
				return
			}
			// Timestamp the observed answer, not the launch. Sol can be saved
			// and used by the channel while this account's Astra is still busy.
			save, done := context.WithTimeout(s.ctx, 5*time.Second)
			defer done()
			_, err := s.db.ExecContext(save, `INSERT INTO channel_monitor_account_intelligence_history(account_id,model,checked_at,status,latency_ms,detail) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`, account.ID, model, time.Now().UTC(), point.Status, point.LatencyMs, point.Detail)
			if err != nil {
				slog.Warn("account intelligence: save failed", "account_id", account.ID, "model", model)
			}
		}(model)
	}
	pending.Wait()
}
