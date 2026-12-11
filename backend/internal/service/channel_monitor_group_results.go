package service

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
)

// Each lateral lookup uses (account_id, model, checked_at DESC). The last
// scored group result consumes the observations leading to it. In a large
// pool coverage can accumulate over several sampling rounds without counting
// an old green on every refresh or treating unchecked members as wrong.
const intelligenceGroupSourceSQL = `SELECT h.checked_at,h.status,h.latency_ms,
 CASE WHEN h.detail LIKE 'timeout%' THEN 'timeout' ELSE '' END
 FROM account_groups ag
 CROSS JOIN LATERAL (
   SELECT checked_at,status,latency_ms,detail FROM channel_monitor_account_fingerprints
   WHERE account_id=ag.account_id AND model=$2 AND checked_at >= ag.created_at
     AND checked_at>GREATEST($3::timestamptz,COALESCE((
       SELECT checked_at FROM channel_monitor_group_fingerprints
       WHERE group_id=$1 AND model=$2 AND status IN ('green','yellow')
       ORDER BY checked_at DESC LIMIT 1),$3))
     AND checked_at<$4 ORDER BY checked_at DESC LIMIT 1
 ) h WHERE ag.group_id=$1 AND ag.account_id=ANY($5)`

func (s *ChannelMonitorIntelligence) aggregateGroup(group IntelligenceGroup, round time.Time, model string) {
	if s.accountTest == nil || s.accountTest.accountRepo == nil || s.accountTest.openaiGatewayService == nil || s.db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
	defer cancel()
	release, ok := tryAcquireSingletonLeaderLock(ctx, nil, s.db, "channel-monitor-intelligence-group:"+strconv.FormatInt(group.ID, 10), s.owner, time.Minute)
	if !ok {
		return
	}
	defer release()
	accounts, err := s.accountTest.accountRepo.ListSchedulableByGroupIDAndPlatform(ctx, group.ID, PlatformOpenAI)
	if err != nil {
		slog.Warn("intelligence monitor: list group members failed", "group_id", group.ID)
		return
	}
	gateway := s.accountTest.openaiGatewayService
	ctx = gateway.withOpenAIGroupPrivacyRequirement(ctx, &group.ID)
	ids := make([]int64, 0, len(accounts))
	for i := range accounts {
		if gateway.eligibleIntelligenceMember(ctx, &accounts[i], group.ID, model) {
			ids = append(ids, accounts[i].ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	last, err := s.repo.Latest(ctx, model, group.ID)
	if err != nil {
		return
	}
	// Use a closed minute. A late completion is timestamped when persisted
	// and belongs to its own later minute; there is no speculative backfill.
	end := round.UTC().Truncate(IntelligenceInterval)
	rows, err := s.db.QueryContext(ctx, intelligenceGroupSourceSQL, group.ID, model, end.Add(-IntelligenceSlots*IntelligenceInterval), end, pq.Array(ids))
	if err != nil {
		slog.Warn("intelligence monitor: read account observations failed", "group_id", group.ID)
		return
	}
	defer rows.Close()
	points := make([]IntelligencePoint, 0, len(ids))
	for rows.Next() {
		var p IntelligencePoint
		if err := rows.Scan(&p.CheckedAt, &p.Status, &p.LatencyMs, &p.Detail); err != nil {
			return
		}
		points = append(points, p)
	}
	if rows.Err() != nil {
		return
	}
	point, ok := summarizeAccountIntelligence(points, len(ids), last)
	if ok {
		if err := s.repo.Save(ctx, model, group.ID, point); err != nil {
			slog.Warn("intelligence monitor: save account summary failed", "group_id", group.ID)
		}
	}
}

func (s *OpenAIGatewayService) eligibleIntelligenceMember(ctx context.Context, account *Account, groupID int64, model string) bool {
	if !intelligenceAccountInGroup(account, groupID) || s.checkLoadedOpenAIAccountBeforeProfit(ctx, account, &groupID, PlatformOpenAI, model, false, "") == nil {
		return false
	}
	vetoed, _ := openAIProfitControlVetoReason(ctx, account)
	return !vetoed
}

func summarizeAccountIntelligence(points []IntelligencePoint, members int, last *IntelligencePoint) (IntelligencePoint, bool) {
	var newest IntelligencePoint
	for _, p := range points {
		if p.CheckedAt.After(newest.CheckedAt) {
			newest = p
		}
	}
	if members == 0 || newest.CheckedAt.IsZero() || (last != nil && !newest.CheckedAt.After(last.CheckedAt)) {
		return IntelligencePoint{}, false
	}
	slot := newest.CheckedAt.Truncate(IntelligenceInterval)
	allWrong := len(points) == members
	detail := "unavailable"
	for _, p := range points {
		if p.Status != "yellow" {
			allWrong = false
		}
		if p.CheckedAt.Before(slot) {
			continue
		}
		if p.Status == "green" {
			return IntelligencePoint{CheckedAt: newest.CheckedAt, LatencyMs: p.LatencyMs, Status: "green", Detail: "account_fingerprint_match"}, true
		}
		if p.Status == "red" && strings.HasPrefix(p.Detail, "timeout") {
			detail = "timeout"
		}
	}
	if allWrong {
		return IntelligencePoint{CheckedAt: newest.CheckedAt, LatencyMs: newest.LatencyMs, Status: "yellow", Detail: "all_accounts_fingerprint_mismatch"}, true
	}
	return IntelligencePoint{CheckedAt: newest.CheckedAt, LatencyMs: newest.LatencyMs, Status: "red", Detail: detail}, true
}
