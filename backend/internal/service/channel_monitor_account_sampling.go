package service

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/lib/pq"
)

// A single-model public rollout must not disable independent checks for
// accounts that only expose 6.2. Never expand the configuration used by
// channel snapshots, aggregation, or public display.
func independentFingerprintFallback(models []string) []string {
	if len(models) == 1 && models[0] == "gpt-6.3-astra" {
		return IntelligenceModels
	}
	return nil
}

func pendingAccountFingerprints(a *Account, models, sampled []string, independent bool) []string {
	if fallback := independentFingerprintFallback(models); independent && len(fallback) > 0 && !a.IsModelSupported(models[0]) {
		models = fallback
	}
	var pending []string
	for _, model := range models {
		if !slices.Contains(sampled, model) && a.IsModelSupported(model) {
			pending = append(pending, model)
		}
	}
	return pending
}

// Select IDs and current-window progress before hydrating the bounded page. An account can
// belong to several groups; its independent switch and all displayed channels
// still produce a single job. Rotate past the cursor first, then prioritize
// empty arrays so fallback results go behind fresh IDs on each side.
// The last check under the account lock still protects against concurrent writers.
const intelligenceCandidateSQL = `SELECT a.id,bool_or(g.account_intelligence_enabled),
 ARRAY(SELECT f.model FROM channel_monitor_account_fingerprints f
       WHERE f.account_id=a.id AND f.started_at>=$4 AND f.model=ANY($6::text[]) ORDER BY f.model) AS sampled
 FROM account_groups ag JOIN groups g ON g.id=ag.group_id
 JOIN accounts a ON a.id=ag.account_id
 WHERE g.deleted_at IS NULL AND g.platform='openai' AND g.status='active'
 AND (g.account_intelligence_enabled OR g.id=ANY($1))
 AND a.deleted_at IS NULL AND a.platform='openai' AND a.status='active'
 AND EXISTS (SELECT 1 FROM unnest($5::text[]) requested(model) WHERE NOT EXISTS (
 SELECT 1 FROM channel_monitor_account_fingerprints f WHERE f.account_id=a.id AND f.model=requested.model AND f.started_at>=$4))
 GROUP BY a.id ORDER BY (a.id<=$2),sampled,a.id LIMIT $3`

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
	groups, models, err := s.monitoredGroups(ctx)
	if err != nil {
		slog.Warn("account intelligence: channel scope unavailable")
		return
	}
	channels := make([]int64, 0, len(groups))
	for _, g := range groups {
		channels = append(channels, g.ID)
	}
	window := fingerprintWindow(time.Now())
	rows, err := s.db.QueryContext(ctx, intelligenceCandidateSQL, pq.Array(channels), s.accountCursor, 4*accountIntelligenceConcurrency, window, pq.Array(models), pq.Array(independentFingerprintFallback(models)))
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
	independent := make(map[int64]bool)
	sampled := make(map[int64][]string)
	for rows.Next() {
		var id int64
		var all bool
		var done pq.StringArray
		if err = rows.Scan(&id, &all, &done); err != nil {
			break
		}
		ids = append(ids, id)
		independent[id] = all
		sampled[id] = done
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

		var supported []string
		for _, model := range pendingAccountFingerprints(a, models, sampled[id], independent[id]) {
			if independent[id] {
				supported = append(supported, model)
				continue
			}
			for _, g := range channels {
				if gateway.eligibleIntelligenceMember(privacy[g], a, g, model) {
					supported = append(supported, model)
					break
				}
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
		go func(account *Account, models []string) {
			defer s.wg.Done()
			defer func() { s.accountMu.Lock(); delete(s.runningAccounts, account.ID); s.accountMu.Unlock() }()
			s.sampleAccount(account, models, window)
		}(a, supported)
		free--
		if free == 0 {
			break
		}
	}
}

func (s *ChannelMonitorIntelligence) sampleAccount(account *Account, models []string, window time.Time) {
	ctx, cancel := context.WithTimeout(s.ctx, fingerprintBudget+10*time.Second)
	defer cancel()
	release, ok := tryAcquireSingletonLeaderLock(ctx, nil, s.db, "channel-monitor-account-intelligence:"+strconv.FormatInt(account.ID, 10), s.owner, fingerprintBudget+20*time.Second)
	if !ok {
		return
	}
	defer release()
	// A second instance can acquire the lock after the first already finished.
	// The model-specific check under that lock prevents a second paid request.
	if !fingerprintWindow(time.Now()).Equal(window) {
		return
	}
	accountSlots := make(chan struct{}, max(1, min(account.Concurrency, 3*len(models))))
	var pending sync.WaitGroup
	for _, model := range models {
		var recent bool
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM channel_monitor_account_fingerprints WHERE account_id=$1 AND model=$2 AND started_at>=$3)`, account.ID, model, window).Scan(&recent)
		if err != nil || recent {
			continue
		}
		pending.Add(1)
		go func(model string) {
			defer pending.Done()
			point := s.fingerprintAccount(ctx, account, model, accountSlots, window)
			if s.ctx.Err() != nil {
				return
			}
			// Timestamp the observed answer, not the launch. Sol can be saved
			// and used by the channel while this account's Astra is still busy.
			save, done := context.WithTimeout(s.ctx, 5*time.Second)
			defer done()
			_, err := s.db.ExecContext(save, `INSERT INTO channel_monitor_account_fingerprints(account_id,model,checked_at,status,latency_ms,detail,started_at) VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT DO NOTHING`, account.ID, model, time.Now().UTC(), point.Status, point.LatencyMs, point.Detail, window)
			if err != nil {
				slog.Warn("account intelligence: save failed", "account_id", account.ID, "model", model)
			}
		}(model)
	}
	pending.Wait()
}
