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

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	"github.com/Wei-Shaw/sub2api/internal/pkg/fingerprint"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

const (
	IntelligenceModel    = "gpt-6.2-sol"
	IntelligenceInterval = 60 * time.Second
	IntelligenceTimeout  = 180 * time.Second
	// A 6.2 probe can take more than two minutes before the first event.
	// Fast transport failures may retry within a single shared budget.
	IntelligenceProbeBudget = IntelligenceTimeout + 5*time.Second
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
var IntelligenceModels = []string{IntelligenceModel, "gpt-6.2-astra"}

type IntelligencePoint struct {
	Expected    int       `json:"expected,omitempty"`
	Passed      int       `json:"passed,omitempty"`
	Failed      int       `json:"failed,omitempty"`
	Unavailable int       `json:"unavailable,omitempty"`
	WindowStart time.Time `json:"window_start,omitzero"` // Scheduled fingerprint round; CheckedAt records actual completion.
	CheckedAt   time.Time `json:"checked_at"`
	Status      string    `json:"status"`
	LatencyMs   int       `json:"latency_ms"`
	Detail      string    `json:"detail,omitempty"`
}

type IntelligenceAnswerBucket struct {
	Expected    int       `json:"expected,omitempty"`
	Unavailable int       `json:"unavailable,omitempty"`
	Detail      string    `json:"detail,omitempty"`
	BucketStart time.Time `json:"bucket_start"`
	Passed      int       `json:"passed"`
	Failed      int       `json:"failed"`
}

type IntelligenceUptime struct {
	Expected           int                 `json:"expected,omitempty"`
	Passed             int                 `json:"passed"`
	Failed             int                 `json:"failed"`
	Unavailable        int                 `json:"unavailable"`
	Detail             string              `json:"detail,omitempty"`
	Source             string              `json:"source,omitempty"`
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
	Latest(context.Context, string, int64) (*IntelligencePoint, error)
	Save(context.Context, string, int64, IntelligencePoint) error
	History(context.Context, string, []int64, time.Time, time.Time, time.Duration) (map[int64][]IntelligencePoint, error)
	AnswerBuckets(context.Context, string, []int64, ChannelMonitorV2Filter) (map[int64][]IntelligenceAnswerBucket, error)
	Prune(context.Context, time.Time) error
}

// This worker is separate from the retired V1 probes and passive V2 scorer.
// Reads never trigger paid requests, and only configured OpenAI groups run.
type ChannelMonitorIntelligence struct {
	repo             IntelligenceRepository
	v2               ChannelMonitorV2Repository
	keys             *APIKeyService
	settings         channelMonitorRuntimeReader
	db               *sql.DB
	endpoint         string
	client           *http.Client
	owner            string
	ctx              context.Context
	cancel           context.CancelFunc
	wg               sync.WaitGroup
	startOnce        sync.Once
	stopOnce         sync.Once
	accountTest      *AccountTestService
	accountMu        sync.Mutex
	runningAccounts  map[int64]bool
	accountCursor    int64
	fingerprintSlots chan struct{}

	groupMu             sync.Mutex
	runningGroups       map[int64]bool
	lastDispatchedGroup int64
}

func NewChannelMonitorIntelligence(repo IntelligenceRepository, v2 ChannelMonitorV2Repository, keys *APIKeyService, settings channelMonitorRuntimeReader, db *sql.DB, endpoint string) *ChannelMonitorIntelligence {
	ctx, cancel := context.WithCancel(context.Background())
	return &ChannelMonitorIntelligence{
		repo: repo, v2: v2, keys: keys, settings: settings, db: db,
		fingerprintSlots: make(chan struct{}, 32), runningGroups: make(map[int64]bool), runningAccounts: make(map[int64]bool),
		endpoint: strings.TrimRight(endpoint, "/") + "/v1/responses",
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
		s.wg.Add(3)
		go func() { defer s.wg.Done(); fingerprint.RunUpdater(s.ctx) }()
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

func (s *ChannelMonitorIntelligence) fingerprintConfig(ctx context.Context) (*ChannelMonitorV2Config, error) {
	if s.v2 == nil {
		return nil, nil
	}
	return s.v2.GetConfig(ctx)
}
func (s *ChannelMonitorIntelligence) monitoredGroups(ctx context.Context) ([]IntelligenceGroup, []string, error) {
	cfg, err := s.fingerprintConfig(ctx)
	if err != nil {
		return nil, nil, err
	}
	models := selectedFingerprints(cfg)
	if cfg != nil && cfg.Enabled {
		for _, p := range cfg.Platforms {
			if p.Platform == PlatformOpenAI && p.Enabled {
				groups, err := s.repo.ListGroups(ctx, cfg.GroupIDs)
				return groups, models, err
			}
		}
	}
	return nil, models, nil
}

func (s *ChannelMonitorIntelligence) tick() {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	if s.settings == nil || !s.settings.GetChannelMonitorRuntime(ctx).PassiveAggregationAllowed() {
		return
	}
	groups, models, err := s.monitoredGroups(ctx)
	if err != nil {
		slog.Warn("intelligence monitor: list groups failed")
		return
	}
	now := time.Now().UTC()
	// Snapshot all configured groups in the same launch minute, even when
	// there are more groups than workers. Jobs share the existing concurrency cap.
	lanes := min(len(groups), intelligenceConcurrency)
	if lanes > 0 {
		s.dispatchGroups(groups[:lanes], now, func(g IntelligenceGroup, t time.Time) {
			for i, first := range groups[:lanes] {
				if first.ID != g.ID {
					continue
				}
				for j := i; j < len(groups) && s.ctx.Err() == nil; j += lanes {
					s.aggregateGroup(groups[j], t, models)
				}
				return
			}
		})
	}
	if now.Minute() == 0 {
		if err := s.repo.Prune(ctx, now.Add(-30*24*time.Hour)); err != nil && ctx.Err() == nil {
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

func (s *ChannelMonitorIntelligence) checkGroup(ctx context.Context, group IntelligenceGroup, round time.Time, probe func(context.Context, IntelligenceGroup) (IntelligencePoint, bool)) {
	lock := "channel-monitor-intelligence-group:" + strconv.FormatInt(group.ID, 10)
	release, acquired := tryAcquireSingletonLeaderLock(ctx, nil, s.db, lock, s.owner, 2*time.Minute)
	if !acquired {
		return
	}
	defer release()

	// Check the last recorded minute while holding the cross-replica group lock.
	last, err := s.repo.Latest(ctx, IntelligenceModel, group.ID)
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
	if err := s.repo.Save(saveCtx, IntelligenceModel, group.ID, point); err != nil {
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
		attemptTimedOut := errors.Is(attemptCtx.Err(), context.DeadlineExceeded)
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
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline) - delay
			// A request that already used its full timeout needs another
			// complete attempt. Do not send another paid probe for a few seconds.
			if remaining <= 0 || (attemptTimedOut && remaining < policy.timeout) {
				break
			}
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
	reason, _, _ := strings.Cut(point.Detail, ":")
	switch reason {
	case "insufficient_samples", "network_error", "timeout", "queue_timeout", "timeout_or_read_error", "invalid_response", "response_error", "stream_incomplete", "empty_response":
		return true
	}
	code, err := strconv.Atoi(strings.TrimPrefix(reason, "http_"))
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
	ID         string                   `json:"id"`
	Type       string                   `json:"type"`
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
	return s.sendAccountProbe(parent, account, key, model, IntelligencePrompt, 0, classifyIntelligenceText)
}

func (s *ChannelMonitorIntelligence) sendAccountProbe(parent context.Context, account *Account, key *APIKey, model, prompt string, expected int, interpret func(string) IntelligencePoint) (IntelligencePoint, time.Duration) {
	ctx, cancel := context.WithCancel(withIntelligenceProbeDeadline(parent))
	defer cancel()
	point := IntelligencePoint{Status: "red", Detail: "response_error"}
	if s.accountTest == nil || s.accountTest.openaiGatewayService == nil {
		point.Detail = "request_error"
		return point, 0
	}
	body := map[string]any{"model": model, "input": []map[string]string{{"role": "user", "content": prompt}}, "stream": true, "store": false}
	if expected > 0 {
		// Use the official request body. Forward supplies the account credential
		// and chooses the actual upstream URL, both of which must stay private.
		req, buildErr := lmfpd.BuildRequest(lmfpd.DetectConfig{BaseURL: "https://localhost/v1", APIKey: "internal", Model: model, API: lmfpd.APIResponses}, prompt)
		if buildErr != nil {
			return IntelligencePoint{Status: "red", Detail: "request_error"}, 0
		}
		body = req.Body
	} else {
		body["input"] = []map[string]any{{"type": "message", "role": "user", "content": []map[string]string{{"type": "input_text", "text": prompt}}}}
		body["reasoning"] = map[string]string{"effort": "medium"}
	}
	payload, _ := json.Marshal(body)
	recorder := &intelligenceStreamRecorder{ResponseRecorder: httptest.NewRecorder(), cancel: cancel}
	if expected > 0 {
		timer := time.AfterFunc(fingerprintFirstByteTimeout, cancel)
		defer timer.Stop()
		recorder.sample = &fingerprintSample{expected: expected, path: "/v1/responses", firstByte: func() { timer.Stop() }}
	}
	c, _ := gin.CreateTestContext(recorder)
	SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(payload)).WithContext(ctx)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("Accept", "text/event-stream")
	c.Request.Header.Set("User-Agent", "sub2api-intelligence-uptime/1.0")
	if key != nil {
		c.Set("api_key", key)
		c.Request.Header.Set("Authorization", "Bearer "+key.Key)
	}
	_, err := s.accountTest.openaiGatewayService.Forward(ctx, c, account, payload)
	if sample := recorder.sample; sample != nil {
		sample.finish()
		if parent.Err() != nil || (!sample.stopped() && (ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded))) {
			point.Detail = "timeout"
			if sample.queued {
				point.Detail = "queue_timeout"
			}
			return point, 0
		}
	} else if parent.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
		point.Detail = intelligenceTimeoutReason(recorder.Body.String())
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
	if sample := recorder.sample; sample != nil {
		if err != nil && !sample.stopped() && sample.kept.Len() == 0 {
			point.Detail = "timeout_or_read_error"
			return point, 0
		}
		return sample.result(interpret), 0
	}
	result := interpretIntelligenceStream(recorder.Body.String(), interpret)
	if err != nil {
		// The gateway may return a read error after forwarding the deltas.
		// Keep an incomplete-stream diagnostic even if those deltas spell 21.
		if strings.TrimSpace(recorder.Body.String()) == "" {
			point.Detail = "timeout_or_read_error"
			return point, 0
		}
		if result.Detail == "stream_incomplete" || errors.Is(err, ErrOpenAIUpstreamStreamTruncated) || errors.Is(err, io.ErrUnexpectedEOF) {
			point.Detail = "stream_incomplete"
		}
		return point, 0
	}
	return result, 0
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
	// Visibility follows any configured model, including accounts that only support the second one.
	groups, models, err := s.monitoredGroups(ctx)
	if err != nil {
		return nil, err
	}
	channels := make([]int64, 0, len(groups))
	for _, g := range groups {
		channels = append(channels, g.ID)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT a.id,bool_or(g.account_intelligence_enabled) FROM accounts a
        JOIN account_groups ag ON ag.account_id=a.id
        JOIN groups g ON g.id=ag.group_id AND g.deleted_at IS NULL AND g.platform='openai'
            AND g.status='active' AND (g.account_intelligence_enabled OR g.id=ANY($2))
        WHERE a.id=ANY($1) AND a.deleted_at IS NULL AND a.platform='openai' AND a.status='active'
        GROUP BY a.id HAVING bool_or(g.account_intelligence_enabled) OR EXISTS (
            SELECT 1 FROM channel_monitor_account_fingerprints h WHERE h.account_id=a.id
            AND h.model=ANY($3) AND h.started_at>=$4)
        ORDER BY a.id`, pq.Array(ids), pq.Array(channels), pq.Array(models), start)
	if err != nil {
		return nil, err
	}
	var accountIDs []int64
	independent := make(map[int64]bool, len(ids))
	for rows.Next() {
		var id int64
		var all bool
		if err := rows.Scan(&id, &all); err != nil {
			rows.Close()
			return nil, err
		}
		accountIDs = append(accountIDs, id)
		independent[id] = all
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(accountIDs) == 0 {
		return out, nil
	}
	history, err := s.db.QueryContext(ctx, `SELECT account_id, model, checked_at, status, latency_ms, started_at, detail
		FROM channel_monitor_account_fingerprints
		WHERE account_id=ANY($1) AND started_at>=$2 AND started_at<$3
		ORDER BY account_id, model, started_at`, pq.Array(accountIDs), start, end)
	if err != nil {
		return nil, err
	}
	defer history.Close()
	type source struct {
		accountID int64
		model     string
	}
	points := make(map[source][]IntelligencePoint, len(accountIDs)*len(models))
	for history.Next() {
		var accountID int64
		var model string
		var checked, started time.Time
		var status, detail string
		var latency int64
		if err := history.Scan(&accountID, &model, &checked, &status, &latency, &started, &detail); err != nil {
			return nil, err
		}
		key := source{accountID, model}
		points[key] = append(points[key], IntelligencePoint{WindowStart: started, CheckedAt: checked, Status: status, LatencyMs: int(latency), Detail: FingerprintReason(detail)})
	}
	if err := history.Err(); err != nil {
		return nil, err
	}
	fallback := independentFingerprintFallback(models)
	for _, id := range accountIDs {
		visible := models
		if independent[id] && len(fallback) > 0 && len(points[source{id, models[0]}]) == 0 {
			// Only list models actually observed for this account while the
			// configured probe is absent. Never relabel a 6.2 point as 6.3.
			var previous []string
			for _, model := range fallback {
				if len(points[source{id, model}]) > 0 {
					previous = append(previous, model)
				}
			}
			if len(previous) > 0 {
				visible = previous
			}
		}
		for _, model := range visible {
			view := IntelligenceUptime{
				Model: model, IntervalSeconds: int(fingerprintInterval.Seconds()), TimeoutSeconds: int(fingerprintTimeout.Seconds()),
				RetryMaxAttempts: fingerprintMaxRounds, RetryBudgetSeconds: int(fingerprintBudget.Seconds()), Status: "unknown",
				Points: []IntelligencePoint{}, WindowStart: start, BucketSeconds: 60, WindowPoints: IntelligenceSlots,
			}
			if records := points[source{id, model}]; len(records) > 0 {
				view.Points = records
				last := records[len(records)-1]
				view.CheckedAt = &last.CheckedAt
				view.Status, view.Detail = last.Status, last.Detail
				if time.Since(last.CheckedAt) > 2*fingerprintInterval {
					view.Status = "stale"
				}
			}
			out = append(out, AccountIntelligenceView{AccountID: id, Model: model, Uptime: view})
		}
	}
	return out, nil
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
	cfg, err := s.fingerprintConfig(ctx)
	if err != nil {
		return err
	}
	for i := range matrix.Items {
		matrix.Items[i].IntelligenceModels = nil
		matrix.Items[i].Intelligence = nil
	}
	for _, model := range selectedFingerprints(cfg) {
		if err := s.attachFingerprintModel(ctx, matrix, filter, model, ids, start, end); err != nil {
			return err
		}
	}
	return nil
}

func (s *ChannelMonitorIntelligence) attachFingerprintModel(ctx context.Context, matrix *ChannelMonitorV2Matrix, filter ChannelMonitorV2Filter, model string, ids []int64, start, end time.Time) error {
	points, err := s.repo.History(ctx, model, ids, start, end, IntelligenceInterval)
	if err != nil {
		return err
	}
	latest := make(map[int64]*IntelligencePoint)
	for _, id := range ids {
		if _, ok := latest[id]; ok {
			continue
		}
		last, err := s.repo.Latest(ctx, model, id)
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
		answers, err = s.repo.AnswerBuckets(ctx, model, ids, filter)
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
			Source: "account", Model: model, IntervalSeconds: int(fingerprintInterval.Seconds()),
			TimeoutSeconds: int(fingerprintTimeout.Seconds()), Status: "unknown", Points: history,
			RetryMaxAttempts: fingerprintMaxRounds, RetryBudgetSeconds: int(fingerprintBudget.Seconds()),
			WindowStart: start, BucketSeconds: int(IntelligenceInterval.Seconds()), WindowPoints: IntelligenceSlots,
			AnswerBuckets: answers[*row.GroupID],
		}
		if answers != nil && view.AnswerBuckets == nil {
			view.AnswerBuckets = []IntelligenceAnswerBucket{}
		}
		if last := latest[*row.GroupID]; last != nil {
			view.CheckedAt = &last.CheckedAt
			view.Status = last.Status
			view.Detail = FingerprintReason(last.Detail)
			view.Passed, view.Failed, view.Unavailable, view.Expected = last.Passed, last.Failed, last.Unavailable, last.Expected
			if time.Since(last.CheckedAt) > 2*fingerprintInterval {
				view.Status = "stale"
			}
		}
		if row.Intelligence == nil {
			row.Intelligence = view
		}
		row.IntelligenceModels = append(row.IntelligenceModels, view)
	}
	return nil
}
