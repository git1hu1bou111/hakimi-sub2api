package service

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

const (
	IntelligenceModel    = "gpt-6-astra"
	IntelligenceInterval = 60 * time.Second
	IntelligenceTimeout  = 90 * time.Second
	// Retries share one budget. A single attempt may take up to 90s because slow
	// upstreams (e.g. gpt-6-astra) often need 30-60s; the budget also leaves room
	// for fast-failure retries. A slow probe may skip the next minute's slot.
	IntelligenceProbeBudget = 95 * time.Second
	IntelligenceMaxAttempts = 3
	IntelligenceSlots       = 60
	// A single round cannot promise one-minute coverage beyond this capacity.
	// Oldest-first selection rotates remaining accounts into subsequent rounds.
	accountIntelligenceConcurrency = 16
	// Keep the current six OpenAI groups in the same minute even if every
	// upstream times out, while retaining an explicit concurrency bound.
	intelligenceConcurrency = 8
	IntelligencePrompt      = "在一个黑色的袋子里放有三种口味的糖果，每种糖果有两种不同的形状（圆形和五角星形，不同的形状靠手感可以分辨）。现已知不同口味的糖和不同形状的数量统计如下表。参赛者需要在活动前决定摸出的糖果数目，那么，最少取出多少个糖果才能保证手中同时拥有不同形状的苹果味和桃子味的糖？（同时手中有圆形苹果味匹配五角星桃子味糖果，或者有圆形桃子味匹配五角星苹果味糖果都满足要求）  形状 | 苹果味 | 桃子味 | 西瓜味 圆形 | 7 | 9 | 8 五角星形 | 7 | 6 | 4  不许联网，自己计算。只回答最少取出的糖果总数，使用一个整数，不要解释。"
)

// IntelligenceModels lists the models probed for each account. The account page
// renders one row per model; an account that belongs to several groups is
// probed once per model, not once per group.
var IntelligenceModels = []string{IntelligenceModel, "gpt-6.1-sol"}

type IntelligencePoint struct {
	CheckedAt time.Time `json:"checked_at"`
	Status    string    `json:"status"`
	LatencyMs int       `json:"latency_ms"`
	Detail    string    `json:"detail,omitempty"`
}

type IntelligenceAnswerBucket struct {
	BucketStart time.Time `json:"bucket_start"`
	Passed      int       `json:"passed"`
	Failed      int       `json:"failed"`
}

type IntelligenceUptime struct {
	Model              string              `json:"model"`
	ReasoningEffort    string              `json:"reasoning_effort"`
	IntervalSeconds    int                 `json:"interval_seconds"`
	TimeoutSeconds     int                 `json:"timeout_seconds"`
	RetryMaxAttempts   int                 `json:"retry_max_attempts"`
	RetryBudgetSeconds int                 `json:"retry_budget_seconds"`
	Status             string              `json:"status"`
	CheckedAt          *time.Time          `json:"checked_at,omitempty"`
	PassRate           *float64            `json:"pass_rate,omitempty"`
	Points             []IntelligencePoint `json:"points"`
	WindowStart        time.Time           `json:"window_start"`
	BucketSeconds      int                 `json:"bucket_seconds"`
	WindowPoints       int                 `json:"window_points"`

	// Nil for legacy clients; an opt-in response with zero scored answers sends [].
	AnswerBuckets []IntelligenceAnswerBucket `json:"answer_buckets,omitzero"`
}

type IntelligenceGroup struct {
	ID   int64
	Name string
}

type IntelligenceRepository interface {
	ListGroups(context.Context, []int64) ([]IntelligenceGroup, error)
	KeyCandidates(context.Context, int64) ([]int64, error)
	AdminIDs(context.Context) ([]int64, error)
	Latest(context.Context, int64) (*IntelligencePoint, error)
	Save(context.Context, int64, IntelligencePoint) error
	History(context.Context, []int64, time.Time, time.Time, time.Duration) (map[int64][]IntelligencePoint, error)
	AnswerBuckets(context.Context, []int64, ChannelMonitorV2Filter) (map[int64][]IntelligenceAnswerBucket, error)
	Prune(context.Context, time.Time) error
}

// This worker is separate from the retired V1 probes and passive V2 scorer.
// Reads never trigger paid requests, and only configured OpenAI groups run.
type ChannelMonitorIntelligence struct {
	repo        IntelligenceRepository
	v2          ChannelMonitorV2Repository
	keys        *APIKeyService
	settings    channelMonitorRuntimeReader
	db          *sql.DB
	endpoint    string
	client      *http.Client
	owner       string
	ctx         context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	startOnce   sync.Once
	stopOnce    sync.Once
	accountTest *AccountTestService
	groupSweeps sync.Map // group ID -> *intelligenceGroupSweep

	groupMu             sync.Mutex
	runningGroups       map[int64]bool
	lastDispatchedGroup int64
}

func NewChannelMonitorIntelligence(repo IntelligenceRepository, v2 ChannelMonitorV2Repository, keys *APIKeyService, settings channelMonitorRuntimeReader, db *sql.DB, endpoint string) *ChannelMonitorIntelligence {
	ctx, cancel := context.WithCancel(context.Background())
	return &ChannelMonitorIntelligence{
		repo: repo, v2: v2, keys: keys, settings: settings, db: db,
		runningGroups: make(map[int64]bool),
		endpoint:      strings.TrimRight(endpoint, "/") + "/v1/responses",
		client: &http.Client{
			Timeout: IntelligenceTimeout,
			// Never forward a group credential through an HTTP redirect.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport:     &http.Transport{MaxIdleConns: 4, MaxIdleConnsPerHost: 2, IdleConnTimeout: 90 * time.Second},
		},
		owner: uuid.NewString(), ctx: ctx, cancel: cancel,
	}
}

func (s *ChannelMonitorIntelligence) Start() {
	s.startOnce.Do(func() {
		s.wg.Add(2)
		go func() {
			defer s.wg.Done()
			// Allow the local gateway to start accepting requests before probing.
			timer := time.NewTimer(15 * time.Second)
			defer timer.Stop()
			for {
				select {
				case <-s.ctx.Done():
					return
				case <-timer.C:
					s.tick()
					// Schedule on minute boundaries, not "60s after all requests
					// finish". Slow responses must not lengthen the cadence.
					now := time.Now()
					timer.Reset(time.Until(now.Truncate(IntelligenceInterval).Add(IntelligenceInterval)))
				}
			}
		}()
		go func() {
			defer s.wg.Done()
			timer := time.NewTimer(20 * time.Second)
			defer timer.Stop()
			for {
				select {
				case <-s.ctx.Done():
					return
				case <-timer.C:
					s.tickAccounts()
					timer.Reset(time.Until(time.Now().Truncate(IntelligenceInterval).Add(IntelligenceInterval)))
				}
			}
		}()
	})
}

func (s *ChannelMonitorIntelligence) Stop() {
	s.stopOnce.Do(func() { s.cancel(); s.wg.Wait(); s.client.CloseIdleConnections() })
}

func (s *ChannelMonitorIntelligence) tick() {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if s.settings == nil || !s.settings.GetChannelMonitorRuntime(ctx).PassiveAggregationAllowed() {
		return
	}
	cfg, err := s.v2.GetConfig(ctx)
	if err != nil || cfg == nil || !cfg.Enabled {
		return
	}
	enabled := false
	for _, p := range cfg.Platforms {
		if p.Platform == PlatformOpenAI && p.Enabled {
			enabled = true
		}
	}
	if !enabled {
		return
	}
	groups, err := s.repo.ListGroups(ctx, cfg.GroupIDs)
	if err != nil {
		slog.Warn("intelligence monitor: list groups failed")
		return
	}
	round := time.Now().UTC()
	s.dispatchGroups(groups, round, s.runGroup)
	if round.Minute() == 0 {
		if err := s.repo.Prune(ctx, round.Add(-30*24*time.Hour)); err != nil && ctx.Err() == nil {
			slog.Warn("intelligence monitor: history cleanup failed")
		}
	}
}

// Dispatch returns immediately. A busy group keeps only its own place until
// its request exits. Resume after the last admitted group if capacity is full.
func (s *ChannelMonitorIntelligence) dispatchGroups(groups []IntelligenceGroup, round time.Time, run func(IntelligenceGroup, time.Time)) {
	s.groupMu.Lock()
	defer s.groupMu.Unlock()
	start := 0
	for i, group := range groups {
		if group.ID == s.lastDispatchedGroup {
			start = (i + 1) % len(groups)
			break
		}
	}
	for i := range groups {
		if len(s.runningGroups) >= intelligenceConcurrency || s.ctx.Err() != nil {
			break
		}
		group := groups[(start+i)%len(groups)]
		if s.runningGroups[group.ID] {
			continue
		}
		s.runningGroups[group.ID] = true
		s.lastDispatchedGroup = group.ID
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() {
				s.groupMu.Lock()
				delete(s.runningGroups, group.ID)
				s.groupMu.Unlock()
			}()
			run(group, round)
		}()
	}
}

func (s *ChannelMonitorIntelligence) runGroup(group IntelligenceGroup, round time.Time) {
	ctx, cancel := context.WithTimeout(s.ctx, IntelligenceProbeBudget)
	defer cancel()
	s.checkGroup(ctx, group, round, s.probeGroupAccounts)
}

func (s *ChannelMonitorIntelligence) checkGroup(ctx context.Context, group IntelligenceGroup, round time.Time, probe func(context.Context, IntelligenceGroup) (IntelligencePoint, bool)) {
	lock := "channel-monitor-intelligence-group:" + strconv.FormatInt(group.ID, 10)
	release, acquired := tryAcquireSingletonLeaderLock(ctx, nil, s.db, lock, s.owner, 2*time.Minute)
	if !acquired {
		return
	}
	defer release()

	// Check the last recorded minute while holding the cross-replica group lock.
	last, err := s.repo.Latest(ctx, group.ID)
	if err != nil || !intelligenceProbeDue(last, round) {
		return
	}
	started := time.Now()
	point, complete := probe(ctx, group)
	if s.ctx.Err() != nil {
		return
	}
	if !complete || ctx.Err() != nil {
		point = IntelligencePoint{Status: "red", Detail: "unavailable"}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			point.Detail = "timeout"
		}
	}
	// Associate late results with the minute that launched the probe. Its
	// duration is that attempt's wall time, even for a resumed account sweep.
	point.CheckedAt = round
	point.LatencyMs = int(time.Since(started).Milliseconds())
	saveCtx, done := context.WithTimeout(s.ctx, 5*time.Second)
	defer done()
	if err := s.repo.Save(saveCtx, group.ID, point); err != nil {
		slog.Warn("intelligence monitor: save failed", "group_id", group.ID)
	}
}

// A group is probed at most once per natural minute, including after a restart.
// Minute slots avoid skipping a cycle because of sub-second scheduling jitter.
func intelligenceProbeDue(last *IntelligencePoint, now time.Time) bool {
	return last == nil || last.CheckedAt.Truncate(IntelligenceInterval).Before(now.Truncate(IntelligenceInterval))
}

func (s *ChannelMonitorIntelligence) resolveKey(ctx context.Context, group IntelligenceGroup) (string, error) {
	ids, err := s.repo.KeyCandidates(ctx, group.ID)
	if err != nil {
		return "", err
	}
	for _, id := range ids {
		key, err := s.keys.apiKeyRepo.GetByID(ctx, id)
		if err != nil || key == nil || key.GroupID == nil || *key.GroupID != group.ID ||
			!key.IsActive() || key.IsExpired() || key.IsQuotaExhausted() ||
			key.User == nil || key.User.Status != StatusActive || key.Group == nil || key.Group.Platform != PlatformOpenAI ||
			len(key.IPWhitelist) != 0 || len(key.IPBlacklist) != 0 {
			continue
		}
		user, err := s.keys.userRepo.GetByID(ctx, key.UserID)
		if err != nil || !s.keys.canUserBindGroup(ctx, user, key.Group) {
			continue
		}
		return key.Key, nil
	}
	// Creation uses the ordinary service validation. Never grant a group, balance
	// or subscription to an administrator just to make a probe succeed.
	admins, err := s.repo.AdminIDs(ctx)
	if err != nil {
		return "", err
	}
	for _, id := range admins {
		key, err := s.keys.Create(ctx, id, CreateAPIKeyRequest{Name: "勿删！" + group.Name + "uptime专用", GroupID: &group.ID})
		if err == nil {
			return key.Key, nil
		}
	}
	return "", errors.New("no authorized group credential")
}

func (s *ChannelMonitorIntelligence) probe(parent context.Context, key string) IntelligencePoint {
	return s.probeWithRetry(parent, key, intelligenceRetryPolicy{
		attempts: IntelligenceMaxAttempts, timeout: IntelligenceTimeout,
		budget: IntelligenceProbeBudget, backoff: time.Second,
	})
}

type intelligenceRetryPolicy struct {
	attempts                 int
	timeout, budget, backoff time.Duration
}

// Exactly one final point is persisted by tick. Red intermediate attempts must
// not poison the minute bucket when a later attempt recovers. Valid answers,
// including yellow mismatches, are final and never retried to chase a green.
func (s *ChannelMonitorIntelligence) probeWithRetry(parent context.Context, key string, policy intelligenceRetryPolicy) IntelligencePoint {
	return intelligenceRetry(parent, policy, func(ctx context.Context) (IntelligencePoint, time.Duration) {
		return s.probeOnce(ctx, key)
	})
}

func intelligenceRetry(parent context.Context, policy intelligenceRetryPolicy, probe func(context.Context) (IntelligencePoint, time.Duration)) IntelligencePoint {
	start := time.Now()
	ctx, cancel := context.WithTimeout(parent, policy.budget)
	defer cancel()
	point := IntelligencePoint{CheckedAt: start.UTC(), Status: "red", Detail: "timeout"}
	attempts := 0
	for attempts < policy.attempts && ctx.Err() == nil {
		attempts++
		attemptCtx, done := context.WithTimeout(ctx, policy.timeout)
		result, retryAfter := probe(attemptCtx)
		done()
		point.Status, point.Detail = result.Status, result.Detail
		if attempts == policy.attempts || ctx.Err() != nil || !intelligenceRetryable(result) {
			break
		}
		delay := policy.backoff * time.Duration(attempts)
		if retryAfter > delay {
			delay = retryAfter
		}
		// Respect Retry-After, but never sleep beyond the round budget.
		if deadline, ok := ctx.Deadline(); ok && delay >= time.Until(deadline) {
			break
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	if attempts > 1 {
		point.Detail += fmt.Sprintf("_after_retry_%d", attempts)
	}
	point.LatencyMs = int(time.Since(start).Milliseconds())
	return point
}

func intelligenceRetryable(point IntelligencePoint) bool {
	if point.Status != "red" {
		return false
	}
	switch point.Detail {
	case "network_error", "timeout", "timeout_or_read_error", "invalid_response", "response_error", "stream_incomplete", "empty_response":
		return true
	}
	code, err := strconv.Atoi(strings.TrimPrefix(point.Detail, "http_"))
	return err == nil && (code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || (code >= 500 && code <= 599))
}

func intelligenceRetryAfter(header string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseInt(strings.TrimSpace(header), 10, 64); err == nil && seconds > 0 {
		// Saturate before duration multiplication (untrusted upstream header).
		if seconds >= int64(IntelligenceProbeBudget/time.Second) {
			return IntelligenceProbeBudget
		}
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(header); err == nil && date.After(now) {
		return date.Sub(now)
	}
	return 0
}

func (s *ChannelMonitorIntelligence) probeOnce(ctx context.Context, key string) (IntelligencePoint, time.Duration) {
	point := IntelligencePoint{Status: "red"}
	payload, _ := json.Marshal(map[string]any{
		"model": IntelligenceModel, "input": IntelligencePrompt,
		"reasoning": map[string]string{"effort": "medium"},
		"stream":    false, "store": false, "tools": []any{}, "tool_choice": "none",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(payload))
	if err != nil {
		point.Detail = "request_error"
		return point, 0
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "sub2api-intelligence-uptime/1.0")
	resp, err := s.client.Do(req)
	if err != nil {
		point.Detail = "network_error"
		if ctx.Err() != nil {
			point.Detail = "timeout"
		}
		return point, 0
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if readErr != nil || ctx.Err() != nil {
		point.Detail = "timeout_or_read_error"
		return point, 0
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		point.Detail = fmt.Sprintf("http_%d", resp.StatusCode)
		return point, intelligenceRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	}
	if len(raw) > 1<<20 {
		point.Detail = "response_too_large"
		return point, 0
	}
	return classifyIntelligenceAnswer(raw), 0
}

type intelligenceResponse struct {
	Error      json.RawMessage          `json:"error"`
	Status     string                   `json:"status"`
	OutputText string                   `json:"output_text"`
	Output     []intelligenceOutputItem `json:"output"`
}

type intelligenceOutputItem struct {
	Type    string `json:"type"`
	Role    string `json:"role"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

func (item intelligenceOutputItem) writeText(text *strings.Builder) {
	if item.Type == "message" && item.Role == "assistant" {
		for _, part := range item.Content {
			if part.Type == "output_text" {
				text.WriteString(part.Text)
			}
		}
	}
}

func (r intelligenceResponse) answer() (string, string) {
	if (len(r.Error) > 0 && string(r.Error) != "null") || (r.Status != "" && r.Status != "completed") {
		return "", "response_error"
	}
	if r.OutputText != "" {
		return r.OutputText, ""
	}
	var text strings.Builder
	for _, output := range r.Output {
		output.writeText(&text)
	}
	return text.String(), ""
}

func classifyIntelligenceAnswer(raw []byte) IntelligencePoint {
	var body intelligenceResponse
	if json.Unmarshal(raw, &body) != nil {
		return IntelligencePoint{Status: "red", Detail: "invalid_response"}
	}
	text, problem := body.answer()
	if problem != "" {
		return IntelligencePoint{Status: "red", Detail: problem}
	}
	return classifyIntelligenceText(text)
}

func classifyIntelligenceText(text string) IntelligencePoint {
	point := IntelligencePoint{Status: "yellow", Detail: "answer_mismatch"}
	if strings.TrimSpace(text) == "21" {
		point.Status, point.Detail = "green", "answer_21"
	}
	return point
}

// The gateway owns OAuth refresh, upstream protocol mapping, proxy routing and
// plugin transport. This internal-only call pins the account without exposing a
// client-controlled account selection header or charging an unrelated API key.
func (s *ChannelMonitorIntelligence) probeAccountOnce(ctx context.Context, account *Account) (IntelligencePoint, time.Duration) {
	return s.probeAccountWithKeyOnce(ctx, account, nil, IntelligenceModel)
}

func (s *ChannelMonitorIntelligence) probeAccountWithKeyOnce(parent context.Context, account *Account, key *APIKey, model string) (IntelligencePoint, time.Duration) {
	ctx, cancel := context.WithCancel(withIntelligenceProbeDeadline(parent))
	defer cancel()
	point := IntelligencePoint{Status: "red", Detail: "response_error"}
	if s.accountTest == nil || s.accountTest.openaiGatewayService == nil {
		point.Detail = "request_error"
		return point, 0
	}
	payload, _ := json.Marshal(map[string]any{
		"model": model, "input": IntelligencePrompt,
		"reasoning": map[string]string{"effort": "medium"},
		"stream":    true, "store": false, "tools": []any{}, "tool_choice": "none",
	})
	recorder := &intelligenceStreamRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	c, _ := gin.CreateTestContext(recorder)
	SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(payload)).WithContext(ctx)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("User-Agent", "sub2api-intelligence-uptime/1.0")
	if key != nil {
		c.Set("api_key", key)
		c.Request.Header.Set("Authorization", "Bearer "+key.Key)
	}
	_, err := s.accountTest.openaiGatewayService.Forward(ctx, c, account, payload)
	if parent.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
		point.Detail = "timeout"
		return point, 0
	}
	if recorder.tooLarge {
		point.Detail = "response_too_large"
		return point, 0
	}
	// Forward can request failover before committing any downstream headers.
	// Preserve the upstream status and retry hint for the monitor's retry policy.
	var failover *UpstreamFailoverError
	if errors.As(err, &failover) && failover.StatusCode >= 400 {
		if failover.ConnectionResetBeforeOutput {
			point.Detail = "stream_incomplete"
			return point, 0
		}
		point.Detail = fmt.Sprintf("http_%d", failover.StatusCode)
		retryAfter := intelligenceRetryAfter(failover.ResponseHeaders.Get("Retry-After"), time.Now())
		if failover.UpstreamRetryAfter > retryAfter {
			retryAfter = failover.UpstreamRetryAfter
		}
		return point, retryAfter
	}
	if status := c.Writer.Status(); status < 200 || status >= 300 {
		point.Detail = fmt.Sprintf("http_%d", status)
		return point, intelligenceRetryAfter(recorder.Header().Get("Retry-After"), time.Now())
	}
	result := classifyIntelligenceStream(recorder.Body.String())
	if err != nil {
		// The gateway may return a read error after forwarding the deltas.
		// Keep an incomplete-stream diagnostic even if those deltas spell 21.
		if result.Detail == "stream_incomplete" || errors.Is(err, ErrOpenAIUpstreamStreamTruncated) || errors.Is(err, io.ErrUnexpectedEOF) {
			point.Detail = "stream_incomplete"
		}
		return point, 0
	}
	return result, 0
}

func (s *ChannelMonitorIntelligence) tickAccounts() {
	if s.db == nil || s.accountTest == nil || s.settings == nil ||
		!s.settings.GetChannelMonitorRuntime(s.ctx).PassiveAggregationAllowed() {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, IntelligenceProbeBudget+10*time.Second)
	defer cancel()
	release, acquired := tryAcquireSingletonLeaderLock(ctx, nil, s.db, "channel-monitor-account-intelligence", s.owner, 2*time.Minute)
	if !acquired {
		return
	}
	if release != nil {
		defer release()
	}
	// Oldest due account first. Limit one round to its actual concurrency budget
	// so slow requests do not spill into the next cycle. Groups only decide which
	// accounts participate; the probe itself runs once per account and model.
	rows, err := s.db.QueryContext(ctx, `SELECT a.id, MAX(h.checked_at) AS last_check
		FROM accounts a JOIN account_groups ag ON ag.account_id=a.id
		JOIN groups g ON g.id=ag.group_id AND g.deleted_at IS NULL AND g.platform='openai'
			AND g.status='active' AND g.account_intelligence_enabled=TRUE
		LEFT JOIN LATERAL (SELECT MAX(checked_at) checked_at FROM channel_monitor_account_intelligence_history
			WHERE account_id=a.id) h ON TRUE
		WHERE a.deleted_at IS NULL AND a.platform='openai' AND a.status='active'
		GROUP BY a.id HAVING MAX(h.checked_at) IS NULL OR MAX(h.checked_at)<$1
		ORDER BY MAX(h.checked_at) NULLS FIRST, a.id
		LIMIT $2`, time.Now().UTC().Truncate(IntelligenceInterval), accountIntelligenceConcurrency)
	if err != nil {
		slog.Warn("account intelligence: select failed", "error", err)
		return
	}
	type target struct {
		id int64
	}
	var targets []target
	for rows.Next() {
		var target target
		var last sql.NullTime
		if err := rows.Scan(&target.id, &last); err != nil {
			slog.Warn("account intelligence: scan failed", "error", err)
			rows.Close()
			return
		}
		targets = append(targets, target)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		slog.Warn("account intelligence: rows failed", "error", err)
		return
	}
	rows.Close()
	var wg sync.WaitGroup
	for _, item := range targets {
		wg.Add(1)
		go func(target target) {
			defer wg.Done()
			account, err := s.accountTest.accountRepo.GetByID(ctx, target.id)
			if err != nil || account == nil || account.Platform != PlatformOpenAI || !account.IsActive() {
				return
			}
			// Probe every configured model once for this account. The account may
			// belong to several groups; groups no longer multiply the probes.
			type modelPoint struct {
				model string
				point IntelligencePoint
			}
			var mu sync.Mutex
			results := make([]modelPoint, 0, len(IntelligenceModels))
			var modelWG sync.WaitGroup
			for _, model := range IntelligenceModels {
				if !account.IsModelSupported(model) {
					continue
				}
				modelWG.Add(1)
				go func(model string) {
					defer modelWG.Done()
					point := intelligenceRetry(ctx, intelligenceRetryPolicy{attempts: IntelligenceMaxAttempts, timeout: IntelligenceTimeout,
						budget: IntelligenceProbeBudget, backoff: time.Second}, func(attempt context.Context) (IntelligencePoint, time.Duration) {
						return s.probeAccountWithKeyOnce(attempt, account, nil, model)
					})
					if s.ctx.Err() != nil {
						return
					}
					mu.Lock()
					results = append(results, modelPoint{model: model, point: point})
					mu.Unlock()
				}(model)
			}
			modelWG.Wait()
			if len(results) == 0 {
				return
			}
			saveCtx, done := context.WithTimeout(s.ctx, 5*time.Second)
			defer done()
			for _, result := range results {
				_, err := s.db.ExecContext(saveCtx, `INSERT INTO channel_monitor_account_intelligence_history(account_id,model,checked_at,status,latency_ms,detail)
					VALUES($1,$2,$3,$4,$5,$6)
					ON CONFLICT DO NOTHING`, target.id, result.model, result.point.CheckedAt, result.point.Status, result.point.LatencyMs, result.point.Detail)
				if err != nil {
					slog.Warn("account intelligence: save failed", "account_id", target.id, "model", result.model, "error", err)
				}
			}
		}(item)
	}
	wg.Wait()
	_, _ = s.db.ExecContext(ctx, `DELETE FROM channel_monitor_account_intelligence_history WHERE checked_at<$1`, time.Now().Add(-30*24*time.Hour))
}

type AccountIntelligenceView struct {
	AccountID int64              `json:"account_id"`
	Model     string             `json:"model"`
	Uptime    IntelligenceUptime `json:"uptime"`
}

func (s *ChannelMonitorIntelligence) AccountHistory(ctx context.Context, ids []int64) ([]AccountIntelligenceView, error) {
	end := time.Now().UTC().Truncate(IntelligenceInterval).Add(IntelligenceInterval)
	start := end.Add(-IntelligenceSlots * IntelligenceInterval)
	out := []AccountIntelligenceView{}
	if len(ids) == 0 {
		return out, nil
	}
	// Only accounts that belong to an account-intelligence-enabled OpenAI group
	// participate. Views are seeded for every model so the page renders one row
	// per model even before a probe for that model has landed.
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT a.id FROM accounts a
		JOIN account_groups ag ON ag.account_id=a.id
		JOIN groups g ON g.id=ag.group_id AND g.deleted_at IS NULL AND g.platform='openai'
			AND g.status='active' AND g.account_intelligence_enabled=TRUE
		WHERE a.id=ANY($1) AND a.deleted_at IS NULL AND a.platform='openai' AND a.status='active'
		ORDER BY a.id`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	var accountIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		accountIDs = append(accountIDs, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	index := make(map[[2]any]int, len(accountIDs)*len(IntelligenceModels))
	for _, id := range accountIDs {
		for _, model := range IntelligenceModels {
			index[[2]any{id, model}] = len(out)
			out = append(out, AccountIntelligenceView{AccountID: id, Model: model, Uptime: IntelligenceUptime{
				Model: model, ReasoningEffort: "medium", IntervalSeconds: 60, TimeoutSeconds: 90,
				RetryMaxAttempts: IntelligenceMaxAttempts, RetryBudgetSeconds: 95, Status: "unknown",
				Points: []IntelligencePoint{}, WindowStart: start, BucketSeconds: 60, WindowPoints: IntelligenceSlots,
			}})
		}
	}
	if len(accountIDs) == 0 {
		return out, nil
	}
	history, err := s.db.QueryContext(ctx, `SELECT account_id, model, checked_at, status, latency_ms
		FROM channel_monitor_account_intelligence_history
		WHERE account_id=ANY($1) AND checked_at>=$2 AND checked_at<$3
		ORDER BY account_id, model, checked_at`, pq.Array(accountIDs), start, end)
	if err != nil {
		return nil, err
	}
	defer history.Close()
	for history.Next() {
		var accountID int64
		var model string
		var checked time.Time
		var status string
		var latency int64
		if err := history.Scan(&accountID, &model, &checked, &status, &latency); err != nil {
			return nil, err
		}
		idx, ok := index[[2]any{accountID, model}]
		if !ok {
			continue
		}
		view := &out[idx].Uptime
		point := IntelligencePoint{CheckedAt: checked, Status: status, LatencyMs: int(latency)}
		view.CheckedAt = &point.CheckedAt
		view.Status = point.Status
		if point.Status == "green" || point.Status == "yellow" {
			view.Points = append(view.Points, point)
		}
	}
	return out, history.Err()
}

// Attach uses only already-authorized matrix rows. No key, raw answer or
// upstream error is exposed. A stale latest success never remains green.
func (s *ChannelMonitorIntelligence) Attach(ctx context.Context, matrix *ChannelMonitorV2Matrix, filter ChannelMonitorV2Filter) error {
	if matrix == nil {
		return nil
	}
	var ids []int64
	for _, row := range matrix.Items {
		if row.Platform == PlatformOpenAI && row.GroupID != nil {
			ids = append(ids, *row.GroupID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	// This is a live probe timeline, independent of the passive monitor range.
	// One bar is one minute; never blend it into the V2 five-minute/hour buckets.
	end := time.Now().UTC().Truncate(IntelligenceInterval).Add(IntelligenceInterval)
	start := end.Add(-IntelligenceSlots * IntelligenceInterval)
	points, err := s.repo.History(ctx, ids, start, end, IntelligenceInterval)
	if err != nil {
		return err
	}
	latest := make(map[int64]*IntelligencePoint)
	for _, id := range ids {
		if _, ok := latest[id]; ok {
			continue
		}
		last, err := s.repo.Latest(ctx, id)
		if err != nil {
			return err
		}
		latest[id] = last
	}
	var answers map[int64][]IntelligenceAnswerBucket
	// The passive watermark can shift the displayed 90m grid. Use its final
	// window, but keep probe history independent of passive request coverage.
	filter.Start, filter.End = matrix.Coverage.RequestedStart, matrix.Coverage.RequestedEnd
	if filter.AnswerBuckets && !filter.Start.IsZero() && filter.End.After(filter.Start) && filter.Bucket > 0 {
		answers, err = s.repo.AnswerBuckets(ctx, ids, filter)
		if err != nil {
			answers = nil
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "intelligence monitor: read answer buckets failed", "error", err)
			}
		}
	}
	for i := range matrix.Items {
		row := &matrix.Items[i]
		if row.Platform != PlatformOpenAI || row.GroupID == nil {
			continue
		}
		history := points[*row.GroupID]
		if history == nil {
			history = []IntelligencePoint{}
		}
		view := &IntelligenceUptime{
			Model: IntelligenceModel, ReasoningEffort: "medium", IntervalSeconds: int(IntelligenceInterval.Seconds()),
			TimeoutSeconds: int(IntelligenceTimeout.Seconds()), Status: "unknown", Points: history,
			RetryMaxAttempts: 1, RetryBudgetSeconds: int(IntelligenceProbeBudget.Seconds()), // one attempt per account, then switch
			WindowStart: start, BucketSeconds: int(IntelligenceInterval.Seconds()), WindowPoints: IntelligenceSlots,
			AnswerBuckets: answers[*row.GroupID],
		}
		if answers != nil && view.AnswerBuckets == nil {
			view.AnswerBuckets = []IntelligenceAnswerBucket{}
		}
		if last := latest[*row.GroupID]; last != nil {
			view.CheckedAt = &last.CheckedAt
			view.Status = last.Status
			if time.Since(last.CheckedAt) > 3*IntelligenceInterval {
				view.Status = "stale"
			}
		}
		row.Intelligence = view
	}
	return nil
}
