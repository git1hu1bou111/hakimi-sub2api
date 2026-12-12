package service

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/claude"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/fingerprint"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ip"
	"github.com/google/uuid"
)

const (
	userTestMaxBytes        = 1024 * 1024
	userTestTimeout         = 300 * time.Second
	userTestKindFingerprint = "fingerprint"
)

type userIntelligenceKeyReader interface {
	GetByID(context.Context, int64) (*APIKey, error)
}

type UserIntelligenceTestService struct {
	db       *sql.DB
	keys     userIntelligenceKeyReader
	endpoint string
	client   *http.Client
}

func NewUserIntelligenceTestService(keys *APIKeyService, db *sql.DB, cfg *config.Config) *UserIntelligenceTestService {
	endpoint := fmt.Sprintf("http://127.0.0.1:%d", cfg.Server.Port)
	if v := strings.TrimSpace(os.Getenv("USER_INTELLIGENCE_GATEWAY_URL")); v != "" {
		endpoint = v
	}
	// The destination is operator configured, never supplied by a panel user.
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || (u.Hostname() != "127.0.0.1" && u.Hostname() != "::1") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		panic("USER_INTELLIGENCE_GATEWAY_URL must be an HTTP loopback gateway")
	}
	return &UserIntelligenceTestService{db: db, keys: keys, endpoint: strings.TrimRight(endpoint, "/"), client: &http.Client{
		Timeout: userTestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{Proxy: nil, MaxIdleConns: 16, MaxIdleConnsPerHost: 8, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: fingerprintFirstByteTimeout},
	}}
}

type UserIntelligenceOptions struct {
	groupID           int64
	UnavailableModels map[string]string          `json:"unavailable_models"`
	Kind              string                     `json:"kind"`
	Models            []string                   `json:"models"`
	Questions         []UserIntelligenceQuestion `json:"questions"`
	TimeoutSeconds    int                        `json:"timeout_seconds"`
}
type UserIntelligenceQuestion struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Prompt string `json:"prompt"`
	Status string `json:"status"`
	Answer string `json:"answer,omitempty"`
}
type UserIntelligenceResult struct {
	Verdict  string                   `json:"verdict,omitempty"`
	Reason   string                   `json:"reason,omitempty"`
	Rounds   int                      `json:"rounds,omitempty"`
	Evidence *UserFingerprintEvidence `json:"evidence,omitempty"`
	// Retain the old reports for read-only history.
	Questions           []UserIntelligenceQuestion `json:"questions"`
	HTML                string                     `json:"html,omitempty"`
	Filename            string                     `json:"filename,omitempty"`
	Error               string                     `json:"error,omitempty"`
	InputTokens         int64                      `json:"input_tokens"`
	OutputTokens        int64                      `json:"output_tokens"`
	CacheReadTokens     int64                      `json:"cache_read_tokens"`
	CacheCreationTokens int64                      `json:"cache_creation_tokens"`
	ActualCost          *float64                   `json:"actual_cost,omitempty"`
}

// These are the exact, replayable inputs to the SDK. Never expose gateway
// credentials, request IDs, prompts, raw frames or arbitrary provider text.
type UserFingerprintEvidence struct {
	SDKVersion     string                 `json:"sdk_version"`
	BankBuiltAt    string                 `json:"bank_built_at"`
	BankSHA256     string                 `json:"bank_sha256"`
	ReferenceModel string                 `json:"reference_model"`
	Rounds         []UserFingerprintRound `json:"rounds"`
}

type UserFingerprintRound struct {
	Round      int            `json:"round"`
	Verdict    string         `json:"verdict"`
	Reason     string         `json:"reason"`
	Prediction string         `json:"prediction,omitempty"`
	Confidence *float64       `json:"confidence,omitempty"`
	Outputs    []lmfpd.Output `json:"outputs"`
}

func fingerprintEvidenceOutput(answer string, expected int) lmfpd.Output {
	numbers := lmfpd.ParseNumbers(answer)
	var text strings.Builder
	for i, n := range numbers[:min(len(numbers), max(0, expected))] {
		if i > 0 {
			text.WriteByte(' ')
		}
		text.WriteString(strconv.Itoa(n))
	}
	return lmfpd.Output{Text: text.String(), ExpectedCount: expected}
}

type UserIntelligenceRun struct {
	ID         string                 `json:"id"`
	Model      string                 `json:"model"`
	Kind       string                 `json:"kind"`
	Status     string                 `json:"status"`
	CreatedAt  time.Time              `json:"created_at"`
	DeadlineAt time.Time              `json:"deadline_at"`
	FinishedAt *time.Time             `json:"finished_at"`
	Result     UserIntelligenceResult `json:"result"`
}
type userTestAttempt struct {
	Question            string `json:"question"`
	RequestID           string `json:"request_id"`
	Answer              string `json:"-"`
	Error               string `json:"error,omitempty"`
	Verdict             string `json:"verdict,omitempty"`
	Reason              string `json:"reason,omitempty"`
	terminal            bool
	ElapsedMS           int64 `json:"elapsed_ms"`
	InputTokens         int64 `json:"input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	CacheReadTokens     int64 `json:"cache_read_tokens"`
	CacheCreationTokens int64 `json:"cache_creation_tokens"`
}

// Match exact reference IDs first. Only translate explicit spelling variants
// for scoring. Authorization, requests and billing retain the requested model.
var userTestClaudeVersion = regexp.MustCompile("^claude-([a-z]+)-([0-9]+)-([0-9]+)$")
var userTestGPTEffort = regexp.MustCompile("-(none|minimal|low|medium|high|xhigh|extrahigh)$")

func userTestReference(bank *fingerprint.Bank, model string) string {
	if bank.Supports(model) {
		return model
	}
	id := strings.ToLower(model)
	switch {
	case strings.HasPrefix(id, "claude-"):
		id = claude.DenormalizeModelID(strings.TrimSuffix(normalizeClaudeCodeLongContextModel(id), "-thinking"))
		id = userTestClaudeVersion.ReplaceAllString(id, "claude-$1-$2.$3")
	case strings.HasPrefix(id, "models/gemini-"):
		id = strings.TrimPrefix(id, "models/")
	case strings.HasPrefix(id, "gpt-"):
		id = userTestGPTEffort.ReplaceAllString(id, "")
	}
	if bank.Supports(id) {
		return id
	}
	return ""
}

func (s *UserIntelligenceTestService) ownedKey(ctx context.Context, userID, keyID int64, clientIP string, active bool) (*APIKey, error) {
	k, err := s.keys.GetByID(ctx, keyID)
	if err != nil {
		return nil, err
	}
	if k == nil || k.UserID != userID {
		return nil, ErrAPIKeyNotFound
	}
	if !active {
		return k, nil
	}
	if !k.IsActive() || k.IsExpired() || k.IsQuotaExhausted() || k.User == nil || !k.User.IsActive() {
		return nil, infraerrors.Forbidden("TEST_KEY_UNAVAILABLE", "当前密钥或账户不可用，请检查余额、额度和有效期")
	}
	if k.Group == nil || k.GroupID == nil || k.Group.Status != StatusActive || k.Group.Platform == "" {
		return nil, infraerrors.Forbidden("TEST_GROUP_UNAVAILABLE", "当前分组不可用，无法进行指纹测试")
	}
	if allowed, _ := ip.CheckIPRestriction(clientIP, k.IPWhitelist, k.IPBlacklist); !allowed {
		return nil, infraerrors.Forbidden("TEST_IP_DENIED", "当前 IP 不符合密钥访问限制")
	}
	return k, nil
}

func (s *UserIntelligenceTestService) request(ctx context.Context, headers map[string]string, clientIP, method, path, requestID string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.endpoint+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	req.Header.Set("User-Agent", "hakimi-user-fingerprint-test/1.0")
	if requestID != "" {
		req.Header.Set("X-Request-ID", requestID)
		req.Header.Set("X-Client-Request-ID", requestID)
	}
	// This value comes from the server's trusted client-IP resolver, not a user field.
	if clientIP != "" {
		req.Header.Set("X-Forwarded-For", clientIP)
		req.Header.Set("X-Real-IP", clientIP)
	}
	return s.client.Do(req)
}
func (s *UserIntelligenceTestService) Options(ctx context.Context, userID, keyID int64, clientIP string) (*UserIntelligenceOptions, error) {
	k, err := s.ownedKey(ctx, userID, keyID, clientIP, true)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	resp, err := s.request(ctx, map[string]string{"Authorization": "Bearer " + k.Key}, clientIP, "GET", "/v1/models", "", nil)
	if err != nil {
		return nil, infraerrors.ServiceUnavailable("TEST_MODELS_UNAVAILABLE", "暂时无法读取分组模型，请稍后再试")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, userTestMaxBytes+1))
	if err != nil || len(raw) > userTestMaxBytes || resp.StatusCode != 200 {
		return nil, infraerrors.ServiceUnavailable("TEST_MODELS_UNAVAILABLE", "暂时无法读取分组模型，请检查密钥权限后再试")
	}
	var data struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &data) != nil || data.Data == nil {
		return nil, infraerrors.ServiceUnavailable("TEST_MODELS_UNAVAILABLE", "模型列表格式异常")
	}
	bank, err := fingerprint.Load()
	if err != nil {
		return nil, infraerrors.ServiceUnavailable("TEST_REFERENCE_UNAVAILABLE", "指纹库暂不可用，请稍后再试")
	}
	out := &UserIntelligenceOptions{
		groupID: *k.GroupID, Kind: userTestKindFingerprint, Models: []string{},
		UnavailableModels: map[string]string{}, Questions: []UserIntelligenceQuestion{}, TimeoutSeconds: int(userTestTimeout / time.Second),
	}
	seen := make(map[string]bool, len(data.Data))
	for _, m := range data.Data {
		model := strings.TrimSpace(m.ID)
		if model == "" || seen[model] || !k.Group.ModelAllowlist.Allows(model) {
			continue
		}
		seen[model] = true
		out.Models = append(out.Models, model)
		if userTestReference(bank, model) == "" {
			out.UnavailableModels[model] = "指纹库尚未收录该模型，无法比对"
		}
	}
	return out, nil
}

func (s *UserIntelligenceTestService) Start(ctx context.Context, userID, keyID int64, clientIP, model string) (*UserIntelligenceRun, error) {
	opts, err := s.Options(ctx, userID, keyID, clientIP)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(opts.Models, model) {
		return nil, infraerrors.BadRequest("TEST_MODEL_UNAVAILABLE", "请选择当前分组支持的测试模型")
	}
	if reason := opts.UnavailableModels[model]; reason != "" {
		return nil, infraerrors.BadRequest("TEST_MODEL_NO_REFERENCE", reason)
	}
	k, err := s.ownedKey(ctx, userID, keyID, clientIP, true)
	if err != nil {
		return nil, err
	}
	if *k.GroupID != opts.groupID || !k.Group.ModelAllowlist.Allows(model) {
		return nil, infraerrors.Forbidden("TEST_GROUP_CHANGED", "密钥分组或模型权限已变化，请重新选择")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	// One short global admission lock, shared by replicas; never held during inference.
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(736120041)"); err != nil {
		return nil, err
	}
	var busy bool
	var total int
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM user_intelligence_tests WHERE user_id=$1 AND ((status='running' AND deadline_at>now()) OR created_at>now()-interval '60 seconds'))`, userID).Scan(&busy); err != nil {
		return nil, err
	}
	if busy {
		return nil, infraerrors.TooManyRequests("TEST_BUSY", "请等待当前测试完成，并与上次测试间隔至少 60 秒")
	}
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM user_intelligence_tests WHERE status='running' AND deadline_at>now()`).Scan(&total); err != nil {
		return nil, err
	}
	if total >= 8 {
		return nil, infraerrors.TooManyRequests("TEST_CAPACITY", "测试任务较多，请稍后再试")
	}
	now := time.Now()
	run := &UserIntelligenceRun{ID: uuid.NewString(), Model: model, Kind: opts.Kind, Status: "running", CreatedAt: now, DeadlineAt: now.Add(userTestTimeout), Result: UserIntelligenceResult{Questions: opts.Questions}}
	raw, _ := json.Marshal(run.Result)
	_, err = tx.ExecContext(ctx, `INSERT INTO user_intelligence_tests(id,user_id,api_key_id,group_id,model,kind,result,created_at,deadline_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, run.ID, userID, keyID, *k.GroupID, model, run.Kind, raw, now, run.DeadlineAt)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	// Pass a value copy so the worker cannot race the start response.
	go s.execute(*run, userID, keyID, *k.GroupID, clientIP, lmfpd.GenerateChallenges)
	return run, nil
}

// A slow 6.3 stream can use most of the five-minute run on its own.
// Issue only the current round, limited by the owner's available slots.
// Every request still goes through the authenticated gateway and its limits.
// Preserve challenge order even if the responses arrive out of order.
func (s *UserIntelligenceTestService) fingerprintBatch(ctx context.Context, k *APIKey, ip, model string, pending []lmfpd.Challenge) []userTestAttempt {
	width := min(len(pending), fingerprint.RequiredSamples, max(1, k.User.Concurrency-k.CurrentConcurrency))
	batch := make([]userTestAttempt, width)
	var wg sync.WaitGroup
	for i := range batch {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if recover() != nil {
					batch[i] = userTestAttempt{Error: "测试请求异常终止", terminal: true}
				}
			}()
			started := time.Now()
			batch[i] = s.infer(ctx, k, ip, model, pending[i])
			batch[i].ElapsedMS = time.Since(started).Milliseconds()
		}()
	}
	wg.Wait()
	return batch
}

func (s *UserIntelligenceTestService) execute(run UserIntelligenceRun, userID, keyID, groupID int64, clientIP string, generate func(int) ([]lmfpd.Challenge, error)) {
	ctx, cancel := context.WithDeadline(context.Background(), run.DeadlineAt)
	defer cancel()
	audit := []userTestAttempt{}
	run.Result.Verdict = fingerprint.Unknown
	defer func() {
		if recover() != nil {
			run.Result.Error = "指纹测试异常终止，请稍后重试"
		}
		if run.Status == "running" {
			run.Status = "failed"
			if run.Result.Error == "" || ctx.Err() != nil {
				run.Result.Error = "指纹测试超时，未完成比对"
			}
		}
		t := time.Now()
		run.FinishedAt = &t
		s.persist(run, audit)
	}()
	bank, err := fingerprint.Load()
	if err != nil {
		run.Result.Error = "指纹库暂不可用"
		return
	}
	reference := userTestReference(bank, run.Model)
	if reference == "" {
		run.Result.Error = "指纹库尚未收录该模型，无法比对"
		return
	}
	// Respect the key's own concurrency. Never reuse replies across rounds.
	// Each round has three fresh samples and one full match ends the run.
	const rounds = 3
	// Pin one immutable bank for the whole run, including any retries.
	proof := &UserFingerprintEvidence{
		SDKVersion: fingerprint.SDKVersion, BankBuiltAt: bank.BuiltAt(), BankSHA256: bank.SHA256(),
		ReferenceModel: bank.ReferenceID(reference), Rounds: make([]UserFingerprintRound, 0, rounds),
	}
	run.Result.Evidence = proof
	var mismatch, complete bool
	var lastError string
	for n := 1; n <= rounds && ctx.Err() == nil; n++ {
		questions, err := generate(fingerprint.RequiredSamples)
		if err != nil || len(questions) != fingerprint.RequiredSamples {
			run.Result.Error = "无法生成指纹测试题"
			return
		}
		run.Result.Rounds = n
		proof.Rounds = append(proof.Rounds, UserFingerprintRound{
			Round: n, Verdict: fingerprint.Unknown, Reason: "insufficient_samples",
			Outputs: make([]lmfpd.Output, 0, len(questions)),
		})
		round := &proof.Rounds[n-1]
		for offset := 0; offset < len(questions); {
			if ctx.Err() != nil {
				return
			}
			k, err := s.ownedKey(ctx, userID, keyID, clientIP, true)
			if err != nil || *k.GroupID != groupID || !k.Group.ModelAllowlist.Allows(run.Model) {
				run.Result.Error = "密钥状态、分组或模型权限发生变化，已停止测试"
				return
			}
			batch := s.fingerprintBatch(ctx, k, clientIP, run.Model, questions[offset:])
			failed := false
			for j, a := range batch {
				i := offset + j
				q := questions[i]
				a.Question = fmt.Sprintf("r%d-q%d", n, i+1)
				run.Result.InputTokens += a.InputTokens
				run.Result.OutputTokens += a.OutputTokens
				run.Result.CacheReadTokens += a.CacheReadTokens
				run.Result.CacheCreationTokens += a.CacheCreationTokens
				if a.Error == "" {
					output := fingerprintEvidenceOutput(a.Answer, q.ExpectedCount)
					if bank.Accepts(output) {
						round.Outputs = append(round.Outputs, output)
					} else {
						a.Error = "有效答案不足，无法比对指纹"
					}
				}
				// Persist billing correlation and safe diagnostics only.
				a.Answer = ""
				audit = append(audit, a)
				if a.terminal {
					run.Result.Error = a.Error
				}
				if a.Error != "" {
					lastError = a.Error
					failed = true
				}
			}
			// Keep all attempts in the audit even when a sibling did not finish.
			if run.Result.Error != "" || ctx.Err() != nil {
				return
			}
			if failed {
				break
			}
			offset += len(batch)
		}
		if len(round.Outputs) == fingerprint.RequiredSamples {
			v := bank.Score(reference, round.Outputs)
			round.Verdict, round.Reason = v.Status, v.Reason
			round.Prediction, round.Confidence = v.Prediction, v.Confidence
			last := &audit[len(audit)-1]
			last.Verdict, last.Reason = v.Status, v.Reason
			complete = true
			switch v.Status {
			case fingerprint.Pass:
				run.Status = "completed"
				run.Result.Verdict, run.Result.Reason = fingerprint.Pass, "指纹匹配"
				return
			case fingerprint.Fail:
				mismatch = true
			}
		}
		if n < rounds && ctx.Err() == nil {
			s.persist(run, audit)
		}
	}
	if !complete || ctx.Err() != nil {
		run.Result.Error = lastError
		return
	}
	run.Status = "completed"
	if mismatch {
		run.Result.Verdict, run.Result.Reason = fingerprint.Fail, "未匹配所选模型指纹"
	} else {
		run.Result.Reason = "无法识别有效模型指纹"
	}
}

func (s *UserIntelligenceTestService) persist(run UserIntelligenceRun, audit []userTestAttempt) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, _ := json.Marshal(run.Result)
	private, _ := json.Marshal(audit)
	_, err := s.db.ExecContext(ctx, `UPDATE user_intelligence_tests SET status=$2,result=$3,audit=$4,finished_at=$5 WHERE id=$1`, run.ID, run.Status, result, private, run.FinishedAt)
	if err != nil {
		slog.Error("user intelligence result persistence failed", "run_id", run.ID, "error", err)
	}
}

func (s *UserIntelligenceTestService) Get(ctx context.Context, userID, keyID int64, id string) (*UserIntelligenceRun, error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, ErrAPIKeyNotFound
	}
	if _, err := s.ownedKey(ctx, userID, keyID, "", false); err != nil {
		return nil, err
	}
	run, err := scanUserTest(s.db.QueryRowContext(ctx, `SELECT id,model,kind,status,created_at,deadline_at,finished_at,result FROM user_intelligence_tests WHERE id=$1 AND user_id=$2 AND api_key_id=$3`, id, userID, keyID))
	if err != nil {
		return nil, err
	}
	// On an early SSE cut the final usage event may not have arrived. Don't
	// expose a partial bill while successful requests await ledger entries.
	if run.Status == "running" {
		return run, nil
	}
	var cost sql.NullFloat64
	var input, output, read, write int64
	err = s.db.QueryRowContext(ctx, `SELECT sum(u.actual_cost),
			coalesce(sum(u.input_tokens),0), coalesce(sum(u.output_tokens),0),
			coalesce(sum(u.cache_read_tokens),0), coalesce(sum(u.cache_creation_tokens),0)
		FROM user_intelligence_tests t
			CROSS JOIN LATERAL jsonb_array_elements(t.audit) a
			LEFT JOIN usage_logs u ON u.user_id=$2 AND u.api_key_id=$3
				AND u.request_id IN ('client:' || (a->>'request_id'), 'local:' || (a->>'request_id'))
		WHERE t.id=$1 AND t.user_id=$2 AND t.api_key_id=$3
		HAVING count(*) FILTER (WHERE a->>'error' IS NULL AND u.request_id IS NULL) = 0`,
		id, userID, keyID).Scan(&cost, &input, &output, &read, &write)
	if err == nil && cost.Valid {
		run.Result.ActualCost = &cost.Float64
		run.Result.InputTokens, run.Result.OutputTokens = input, output
		run.Result.CacheReadTokens, run.Result.CacheCreationTokens = read, write
	}
	return run, nil
}
func (s *UserIntelligenceTestService) History(ctx context.Context, userID, keyID int64) ([]*UserIntelligenceRun, error) {
	if _, err := s.ownedKey(ctx, userID, keyID, "", false); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,model,kind,status,created_at,deadline_at,finished_at,result - 'html' - 'evidence' FROM user_intelligence_tests WHERE user_id=$1 AND api_key_id=$2 ORDER BY created_at DESC LIMIT 20`, userID, keyID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []*UserIntelligenceRun{}
	for rows.Next() {
		r, err := scanUserTest(rows)
		if err != nil {
			return nil, err
		}
		for i := range r.Result.Questions {
			r.Result.Questions[i].Answer = ""
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func scanUserTest(row interface{ Scan(...any) error }) (*UserIntelligenceRun, error) {
	var r UserIntelligenceRun
	var raw []byte
	err := row.Scan(&r.ID, &r.Model, &r.Kind, &r.Status, &r.CreatedAt, &r.DeadlineAt, &r.FinishedAt, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAPIKeyNotFound
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(raw, &r.Result); err != nil {
		return nil, err
	}
	if r.Status == "running" && time.Now().After(r.DeadlineAt) {
		r.Status = "failed"
		r.Result.Error = "测试已超时或服务重新启动，请重新发起"
	}
	return &r, nil
}

func (s *UserIntelligenceTestService) infer(parent context.Context, k *APIKey, clientIP, model string, q lmfpd.Challenge) userTestAttempt {
	a := userTestAttempt{RequestID: uuid.NewString()}
	path, protocol := "/v1/responses", lmfpd.APIResponses
	claudeRequest := (k.Group.Platform == PlatformAntigravity || k.Group.Platform == PlatformComposite) && strings.HasPrefix(strings.ToLower(model), "claude-")
	if k.Group.Platform == PlatformAnthropic || claudeRequest {
		path, protocol = "/v1/messages", lmfpd.APIMessages
	}
	// The SDK builds the wire payload and headers only. Always send through
	// our authenticated loopback gateway with the existing client IP and IDs.
	req, err := lmfpd.BuildRequest(lmfpd.DetectConfig{
		BaseURL: s.endpoint + path, API: protocol, APIKey: k.Key, Model: model,
	}, q.Prompt)
	if err != nil {
		a.terminal = true
		a.Error = "无法构建指纹测试请求"
		return a
	}
	data, _ := json.Marshal(req.Body)
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	timer := time.AfterFunc(fingerprintFirstByteTimeout, cancel)
	defer timer.Stop()
	resp, err := s.request(ctx, req.Headers, clientIP, "POST", path, a.RequestID, data)
	if err != nil {
		a.Error = "连接失败或请求超时，本轮未完成"
		return a
	}
	defer func() { _ = resp.Body.Close() }()
	// The gateway generates its own billing/correlation ID. Request headers are
	// deliberately not trusted for deduplication, so retain the returned ID.
	if gatewayID := resp.Header.Get("X-Client-Request-ID"); gatewayID != "" {
		if _, err := uuid.Parse(gatewayID); err == nil {
			a.RequestID = gatewayID
		}
	}
	if resp.StatusCode != 200 {
		a.terminal = resp.StatusCode < 500
		a.Error = fmt.Sprintf("请求失败（HTTP %d），请检查余额、密钥权限或稍后再试", resp.StatusCode)
		return a
	}
	parsed, err := readFingerprintSample(resp.Body, path, resp.Header.Get("Content-Type"), q.ExpectedCount, func() { timer.Stop() })
	parsed.RequestID = a.RequestID
	if err != nil {
		parsed.Error = "响应不完整、超时或超出长度限制，本轮未完成"
	}
	return parsed
}

// After incremental collection, only relevant events remain here. Responses
// may be JSON despite stream=true, or SSE with the wrong Content-Type.
func readUserFingerprintResponses(body io.Reader) (userTestAttempt, error) {
	var a userTestAttempt
	raw, err := io.ReadAll(io.LimitReader(body, fingerprintFrameLimit+1))
	if err != nil {
		return a, err
	}
	if len(raw) > fingerprintFrameLimit {
		return a, errors.New("oversize stream")
	}
	raw = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(raw), []byte("\uFEFF")))
	payload := string(raw)
	var usage OpenAIUsage
	if bodyHasSSEFraming(raw) {
		var parser OpenAIGatewayService
		usage = *parser.parseSSEUsageFromBody(payload)
	} else {
		usage, _ = extractOpenAIUsageFromJSONBytes(raw)
	}
	a.InputTokens = int64(usage.InputTokens)
	a.OutputTokens = int64(usage.OutputTokens)
	a.CacheReadTokens = int64(usage.CacheReadInputTokens)
	a.CacheCreationTokens = int64(usage.CacheCreationInputTokens)
	verdict := interpretIntelligenceStream(payload, func(text string) IntelligencePoint {
		if len(text) > fingerprintAnswerLimit || strings.TrimSpace(text) == "" {
			return IntelligencePoint{Status: "red"}
		}
		a.Answer = text
		return IntelligencePoint{Status: "green"}
	})
	if verdict.Status != "green" {
		a.Answer = ""
		return a, errors.New("incomplete or invalid responses payload")
	}
	return a, nil
}

func readIntelligenceResponse(body io.Reader, path, contentType string) (userTestAttempt, error) {
	if path == "/v1/responses" {
		return readUserFingerprintResponses(body)
	}
	a := userTestAttempt{}
	if path != "/v1/messages" {
		return a, errors.New("unexpected protocol")
	}
	if !strings.Contains(contentType, "text/event-stream") {
		raw, err := io.ReadAll(io.LimitReader(body, fingerprintFrameLimit+1))
		if err != nil || len(raw) > fingerprintFrameLimit {
			return a, errors.New("oversize response")
		}
		var b struct {
			Type    string `json:"type"`
			Stop    string `json:"stop_reason"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Usage json.RawMessage `json:"usage"`
		}
		if json.Unmarshal(raw, &b) != nil || b.Type != "message" || b.Stop != "end_turn" {
			return a, errors.New("incomplete message")
		}
		for _, c := range b.Content {
			if c.Type == "text" {
				if len(c.Text) > fingerprintAnswerLimit-len(a.Answer) {
					return a, errors.New("oversize text")
				}
				a.Answer += c.Text
			}
		}
		readUserTestUsage(b.Usage, &a)
		if strings.TrimSpace(a.Answer) == "" {
			return a, errors.New("empty answer")
		}
		return a, nil
	}
	reader := io.LimitReader(body, fingerprintFrameLimit)
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), fingerprintFrameLimit)
	complete := false
	stopReason := ""
	seenStart := false
	var eventData strings.Builder
	consume := func() error {
		data := strings.TrimSpace(eventData.String())
		eventData.Reset()
		if data == "" || data == "[DONE]" {
			return nil
		}
		var e struct {
			Type         string          `json:"type"`
			Delta        json.RawMessage `json:"delta"`
			Message      json.RawMessage `json:"message"`
			Usage        json.RawMessage `json:"usage"`
			ContentBlock struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content_block"`
		}
		if json.Unmarshal([]byte(data), &e) != nil {
			return errors.New("invalid event")
		}
		switch e.Type {
		case "error", "response.failed", "response.incomplete":
			return errors.New("stream error")
		case "response.completed", "response.done", "response.output_text.delta":
			return errors.New("unexpected protocol")
		case "message_start":
			var m struct {
				Usage json.RawMessage `json:"usage"`
			}
			if json.Unmarshal(e.Message, &m) != nil {
				return errors.New("invalid start")
			}
			readUserTestUsage(m.Usage, &a)
			seenStart = true
		case "content_block_start":
			if e.ContentBlock.Type == "text" {
				a.Answer += e.ContentBlock.Text
			}
		case "content_block_delta":
			var d struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if json.Unmarshal(e.Delta, &d) != nil {
				return errors.New("invalid delta")
			}
			if d.Type == "text_delta" {
				a.Answer += d.Text
			}
		case "message_delta":
			var d struct {
				Stop string `json:"stop_reason"`
			}
			if json.Unmarshal(e.Delta, &d) != nil {
				return errors.New("invalid stop")
			}
			stopReason = d.Stop
			readUserTestUsage(e.Usage, &a)
		case "message_stop":
			complete = seenStart && stopReason == "end_turn"
		}
		if len(a.Answer) > fingerprintAnswerLimit {
			return errors.New("oversize text")
		}
		return nil
	}
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := consume(); err != nil {
				return a, err
			}
			if complete {
				break
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			if eventData.Len() > 0 {
				_ = eventData.WriteByte('\n')
			}
			_, _ = eventData.WriteString(strings.TrimPrefix(line, "data:"))
			if eventData.Len() > fingerprintFrameLimit {
				return a, errors.New("oversize event")
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return a, err
	}
	if eventData.Len() > 0 {
		if err := consume(); err != nil {
			return a, err
		}
	}
	if !complete || strings.TrimSpace(a.Answer) == "" {
		return a, errors.New("incomplete stream")
	}
	return a, nil
}

func readUserTestUsage(raw []byte, a *userTestAttempt) {
	var u struct {
		Input   *int64 `json:"input_tokens"`
		Output  *int64 `json:"output_tokens"`
		Read    *int64 `json:"cache_read_input_tokens"`
		Create  *int64 `json:"cache_creation_input_tokens"`
		Details struct {
			Cached *int64 `json:"cached_tokens"`
		} `json:"input_tokens_details"`
	}
	if json.Unmarshal(raw, &u) != nil {
		return
	}
	if u.Input != nil {
		a.InputTokens = *u.Input
	}
	if u.Output != nil {
		a.OutputTokens = *u.Output
	}
	if u.Read != nil {
		a.CacheReadTokens = *u.Read
	}
	if u.Create != nil {
		a.CacheCreationTokens = *u.Create
	}
	if u.Details.Cached != nil {
		a.CacheReadTokens = *u.Details.Cached
	}
}
