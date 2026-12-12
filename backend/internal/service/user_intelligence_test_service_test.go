//go:build unit

package service

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	"github.com/Wei-Shaw/sub2api/internal/pkg/fingerprint"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type intelligenceTestKeys struct{ key *APIKey }

func (k intelligenceTestKeys) GetByID(context.Context, int64) (*APIKey, error) { return k.key, nil }
func intelligenceFixture() *APIKey {
	id := int64(71)
	return &APIKey{ID: 12, UserID: 7, Key: "test-only-key", Status: StatusActive, GroupID: &id, Group: &Group{ID: id, Status: StatusActive, Platform: PlatformOpenAI}, User: &User{ID: 7, Status: StatusActive}}
}

type intelligenceCapture struct {
	results *[]UserIntelligenceResult
	audits  *[][]userTestAttempt
	audit   bool
}

func (c intelligenceCapture) Match(v driver.Value) bool {
	b, ok := v.([]byte)
	if !ok {
		return false
	}
	if c.audit {
		var a []userTestAttempt
		if json.Unmarshal(b, &a) != nil {
			return false
		}
		*c.audits = append(*c.audits, a)
	} else {
		var r UserIntelligenceResult
		if json.Unmarshal(b, &r) != nil {
			return false
		}
		*c.results = append(*c.results, r)
	}
	return true
}

func TestUserIntelligenceScopeAndOwnership(t *testing.T) {
	k := intelligenceFixture()
	s := &UserIntelligenceTestService{keys: intelligenceTestKeys{k}}
	_, err := s.ownedKey(context.Background(), 99, k.ID, "", false)
	require.ErrorIs(t, err, ErrAPIKeyNotFound)
	for _, platform := range []string{PlatformOpenAI, PlatformAnthropic, PlatformGemini, PlatformComposite, PlatformDeepseek} {
		k.Group.Platform = platform
		*k.GroupID = 159
		_, err = s.ownedKey(context.Background(), 7, 12, "192.0.2.1", true)
		require.NoError(t, err)
	}
	k.IPWhitelist = []string{"192.0.2.1"}
	_, err = s.ownedKey(context.Background(), 7, 12, "192.0.2.2", true)
	require.Error(t, err)
	k.IPWhitelist = nil
	k.Status = "inactive"
	_, err = s.ownedKey(context.Background(), 7, 12, "192.0.2.1", true)
	require.Error(t, err)
	k.Status = StatusActive
	k.Group.Status = "inactive"
	_, err = s.ownedKey(context.Background(), 7, 12, "192.0.2.1", true)
	require.Error(t, err)
	k.Group.Status = StatusActive
	k.Quota, k.QuotaUsed = 2, 2
	_, err = s.ownedKey(context.Background(), 7, 12, "192.0.2.1", true)
	require.Error(t, err)
}

func TestUserIntelligenceReferenceModel(t *testing.T) {
	bank, err := fingerprint.Load()
	require.NoError(t, err)
	for model, want := range map[string]string{
		"gpt-6.3-astra": "gpt-6.3-astra", "gpt-6.2-sol-xhigh": "gpt-6.2-sol",
		"claude-fable-5-2": "claude-fable-5.2", "claude-opus-5-5[1m]": "claude-opus-5.5",
		"claude-haiku-4-5-20251001": "claude-haiku-4.5", "claude-sonnet-5-5": "claude-sonnet-5.5",
		"models/gemini-4-neon": "gemini-4-neon", "deepseek-v4.1-flash": "deepseek-v4.1-flash",
		"gpt-made-up-high": "", "gpt-6.2-sol-private": "", "claude-opus-9-9": "", "gpt-image-1": "",
	} {
		require.Equal(t, want, userTestReference(bank, model), model)
	}
}

func TestUserIntelligenceOptionsOrderAndPayload(t *testing.T) {
	k := intelligenceFixture()
	*k.GroupID = 159
	k.Group.Platform = PlatformComposite
	k.Group.ModelAllowlist = GroupModelAllowlist{Enabled: true, Models: []string{"gpt-*", "claude-*", "gemini-*", "deepseek-*"}}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer test-only-key" {
			t.Error("unexpected model or paid call")
			w.WriteHeader(403)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"gpt-6.3-astra"},{"id":"gpt-image-1"},{"id":"claude-fable-5-2"},{"id":"gpt-6.3-astra"},{"id":"  "},{"id":"gemini-4-neon"},{"id":"deepseek-v4.1-flash"},{"id":"glm-5.4"}]}`)
	}))
	defer upstream.Close()
	s := &UserIntelligenceTestService{keys: intelligenceTestKeys{k}, endpoint: upstream.URL, client: upstream.Client()}
	opts, err := s.Options(context.Background(), 7, 12, "192.0.2.1")
	require.NoError(t, err)
	require.Equal(t, "fingerprint", opts.Kind)
	require.Empty(t, opts.Questions)
	require.Equal(t, []string{"gpt-6.3-astra", "gpt-image-1", "claude-fable-5-2", "gemini-4-neon", "deepseek-v4.1-flash"}, opts.Models)
	require.Len(t, opts.UnavailableModels, 1)
	require.NotEmpty(t, opts.UnavailableModels["gpt-image-1"])
	// Rejected before touching DB or issuing any inference.
	for _, model := range []string{"gpt-image-1", "glm-5.4", "gpt-6.2-sol"} {
		_, err = s.Start(context.Background(), 7, 12, "192.0.2.1", model)
		require.Error(t, err)
	}
}

func TestUserIntelligenceRetriesAndPrivateAudit(t *testing.T) {
	bank, err := fingerprint.Load()
	require.NoError(t, err)
	raw, err := os.ReadFile("../pkg/fingerprint/testdata/6.2-replies.json")
	require.NoError(t, err)
	var samples map[string][]lmfpd.Output
	require.NoError(t, json.Unmarshal(raw, &samples))
	for _, tc := range []struct {
		name            string
		rounds          []string
		status, verdict string
		calls           int
	}{
		{"immediate match", []string{"sol"}, "completed", "pass", 3},
		{"eventual match", []string{"astra", "astra", "sol"}, "completed", "pass", 9},
		{"match after partial", []string{"partial", "sol"}, "completed", "pass", 5},
		{"recovered malformed", []string{"malformed", "sol"}, "completed", "pass", 4},
		{"recovered gateway", []string{"502", "sol"}, "completed", "pass", 4},
		{"all mismatch", []string{"astra", "astra", "astra"}, "completed", "fail", 9},
		{"no usable samples", []string{"malformed", "malformed", "malformed"}, "failed", "unknown", 3},
		{"permission denied", []string{"403"}, "failed", "unknown", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			results := []UserIntelligenceResult{}
			audits := [][]userTestAttempt{}
			var answers []string
			for i, sample := range tc.rounds {
				if output := samples[sample]; len(output) == 3 {
					for _, o := range output {
						answers = append(answers, "private prefix: "+o.Text+" private suffix")
					}
				} else if sample == "partial" {
					answers = append(answers, samples["sol"][0].Text, "malformed")
				} else {
					answers = append(answers, sample)
				}
				status := "running"
				if i == len(tc.rounds)-1 {
					status = tc.status
				}
				mock.ExpectExec("UPDATE user_intelligence_tests").WithArgs(sqlmock.AnyArg(), status, intelligenceCapture{results: &results}, intelligenceCapture{audits: &audits, audit: true}, sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
			}
			var requests atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				index := int(requests.Add(1)) - 1
				var body struct {
					Model        string
					Input        []map[string]string
					Store        bool
					Stream       bool
					Instructions json.RawMessage `json:"instructions"`
					MaxOutput    json.RawMessage `json:"max_output_tokens"`
				}
				if index >= len(answers) || r.URL.Path != "/v1/responses" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "gpt-6.2-sol" || body.Store || !body.Stream || len(body.Input) != 1 || body.Input[0]["content"] != "private challenge" {
					t.Error("unexpected inference")
					w.WriteHeader(400)
					return
				}
				if body.Instructions != nil || body.MaxOutput != nil || r.Header.Get("Accept") != "text/event-stream" || r.Header.Get("Authorization") != "Bearer test-only-key" {
					t.Error("request is not using the default SDK payload and headers")
				}
				if answers[index] == "403" || answers[index] == "502" {
					code := 403
					if answers[index] == "502" {
						code = 502
					}
					w.WriteHeader(code)
					fmt.Fprint(w, "secret upstream credential")
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"status": "completed", "output_text": answers[index], "usage": map[string]int{"input_tokens": 10, "output_tokens": 2}})
			}))
			defer upstream.Close()
			s := &UserIntelligenceTestService{db: db, keys: intelligenceTestKeys{intelligenceFixture()}, endpoint: upstream.URL, client: upstream.Client()}
			round := 0
			generate := func(n int) ([]lmfpd.Challenge, error) {
				require.Equal(t, fingerprint.RequiredSamples, n)
				require.Less(t, round, len(tc.rounds))
				src := samples[tc.rounds[round]]
				if len(src) == 0 {
					src = samples["sol"]
				}
				round++
				var qs []lmfpd.Challenge
				for _, o := range src {
					qs = append(qs, lmfpd.Challenge{Prompt: "private challenge", ExpectedCount: o.ExpectedCount})
				}
				return qs, nil
			}
			s.execute(UserIntelligenceRun{ID: uuid.NewString(), Kind: "fingerprint", Model: "gpt-6.2-sol", Status: "running", DeadlineAt: time.Now().Add(time.Minute), Result: UserIntelligenceResult{Questions: []UserIntelligenceQuestion{}}}, 7, 12, 71, "192.0.2.1", generate)
			require.NoError(t, mock.ExpectationsWereMet())
			require.Equal(t, tc.calls, int(requests.Load()))
			require.Len(t, results, len(tc.rounds))
			final := results[len(results)-1]
			require.Equal(t, tc.verdict, final.Verdict)
			require.Equal(t, len(tc.rounds), final.Rounds)
			require.Equal(t, tc.status == "failed", final.Error != "")
			require.Equal(t, tc.status == "completed", final.Reason != "")
			proof := final.Evidence
			require.NotNil(t, proof)
			require.Equal(t, fingerprint.SDKVersion, proof.SDKVersion)
			require.Equal(t, bank.BuiltAt(), proof.BankBuiltAt)
			require.Equal(t, bank.SHA256(), proof.BankSHA256)
			require.Equal(t, "gpt-6.2-sol", proof.ReferenceModel)
			require.Len(t, proof.Rounds, final.Rounds)
			for i, round := range proof.Rounds {
				require.Equal(t, i+1, round.Round)
				require.NotNil(t, round.Outputs)
				want := len(samples[tc.rounds[i]])
				if tc.rounds[i] == "partial" {
					want = 1
				}
				require.Len(t, round.Outputs, want)
				for _, o := range round.Outputs {
					require.Regexp(t, `^[0-9]+( [0-9]+)*$`, o.Text)
					require.LessOrEqual(t, len(strings.Fields(o.Text)), o.ExpectedCount)
				}
				replayed := bank.Score(proof.ReferenceModel, round.Outputs)
				require.Equal(t, replayed.Status, round.Verdict)
				require.Equal(t, replayed.Reason, round.Reason)
				require.Equal(t, replayed.Prediction, round.Prediction)
				require.Equal(t, replayed.Confidence, round.Confidence)
			}
			var billed int64
			for _, a := range answers {
				if a != "403" && a != "502" {
					billed++
				}
			}
			require.Equal(t, billed*10, final.InputTokens)
			require.Equal(t, billed*2, final.OutputTokens)
			private := audits[len(audits)-1]
			require.Len(t, private, tc.calls)
			ids := map[string]bool{}
			for _, entry := range private {
				require.NotEmpty(t, entry.RequestID)
				require.False(t, ids[entry.RequestID])
				ids[entry.RequestID] = true
				require.Empty(t, entry.Answer)
			}
			public, _ := json.Marshal(results)
			for _, hidden := range []string{"request_id", "private challenge", "secret upstream credential", "private prefix", "private suffix", "test-only-key", samples["sol"][0].Text} {
				require.NotContains(t, string(public), hidden)
			}
		})
	}
}

func TestUserIntelligenceExecutionGuards(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		deadline    time.Duration
		groupID     int64
		denied      bool
		reason      string
	}{
		{"budget exhausted", "gpt-6.3-astra", -time.Minute, 71, false, "超时"},
		{"group changed", "gpt-6.3-astra", time.Minute, 159, false, "分组"},
		{"model removed", "gpt-6.3-astra", time.Minute, 71, true, "权限"},
		{"no reference", "unknown-model", time.Minute, 71, false, "收录"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			var results []UserIntelligenceResult
			var audits [][]userTestAttempt
			mock.ExpectExec("UPDATE user_intelligence_tests").WithArgs(sqlmock.AnyArg(), "failed", intelligenceCapture{results: &results}, intelligenceCapture{audits: &audits, audit: true}, sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
			k := intelligenceFixture()
			k.Group.ModelAllowlist = GroupModelAllowlist{Enabled: tc.denied, Models: []string{"gpt-6.2-sol"}}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Error("denied request reached the inference gateway")
				w.WriteHeader(403)
			}))
			defer upstream.Close()
			s := &UserIntelligenceTestService{db: db, keys: intelligenceTestKeys{k}, endpoint: upstream.URL, client: upstream.Client()}
			s.execute(UserIntelligenceRun{ID: uuid.NewString(), Kind: "fingerprint", Model: tc.model, Status: "running", DeadlineAt: time.Now().Add(tc.deadline)}, 7, 12, tc.groupID, "192.0.2.1", lmfpd.GenerateChallenges)
			require.NoError(t, mock.ExpectationsWereMet())
			require.Len(t, results, 1)
			require.Empty(t, audits[0])
			require.Equal(t, "unknown", results[0].Verdict)
			require.Contains(t, results[0].Error, tc.reason)
		})
	}
}

func TestUserIntelligenceLegacyAndFingerprintHistory(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	s := &UserIntelligenceTestService{db: db, keys: intelligenceTestKeys{intelligenceFixture()}}
	now := time.Now()
	rows := sqlmock.NewRows([]string{"id", "model", "kind", "status", "created_at", "deadline_at", "finished_at", "result"}).
		AddRow(uuid.NewString(), "gpt-6.3-astra", "fingerprint", "completed", now, now, now, []byte(`{"questions":[],"verdict":"pass","rounds":1}`)).
		AddRow(uuid.NewString(), "legacy", "questions", "completed", now, now, now, []byte(`{"questions":[{"id":"older","answer":"private"}]}`))
	mock.ExpectQuery("SELECT id,model,kind,status,created_at,deadline_at,finished_at,result - 'html' - 'evidence' FROM user_intelligence_tests").WithArgs(int64(7), int64(12)).WillReturnRows(rows)
	reports, err := s.History(context.Background(), 7, 12)
	require.NoError(t, err)
	require.Len(t, reports, 2)
	require.Equal(t, "pass", reports[0].Result.Verdict)
	require.Equal(t, 1, reports[0].Result.Rounds)
	require.Empty(t, reports[1].Result.Verdict)
	require.Empty(t, reports[1].Result.Questions[0].Answer)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUserIntelligenceStreamCompletion(t *testing.T) {
	tests := []struct {
		name, kind, body     string
		ok                   bool
		answer               string
		input, output, cache int64
	}{
		{"responses", "/v1/responses", "data: {\"type\":\"response.output_text.delta\",\"delta\":\"21\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output_text\":\"21\",\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"input_tokens_details\":{\"cached_tokens\":4}}}}\n\n", true, "21", 10, 2, 4},
		{"truncated", "/v1/responses", "data: {\"type\":\"response.output_text.delta\",\"delta\":\"21\"}\n\n", false, "", 0, 0, 0},
		{"anthropic", "/v1/messages", "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7,\"cache_read_input_tokens\":3}}}\n\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"<html></html>\"}}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":8}}\n\ndata: {\"type\":\"message_stop\"}\n\n", true, "<html></html>", 7, 8, 3},
		{"anthropic cut off", "/v1/messages", "data: {\"type\":\"message_start\",\"message\":{}}\n\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n", false, "", 0, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a, err := readIntelligenceResponse(strings.NewReader(tc.body), tc.kind, "text/event-stream")
			if !tc.ok {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.answer, a.Answer)
			require.Equal(t, tc.input, a.InputTokens)
			require.Equal(t, tc.output, a.OutputTokens)
			require.Equal(t, tc.cache, a.CacheReadTokens)
		})
	}
	_, err := readIntelligenceResponse(strings.NewReader(strings.Repeat("x", fingerprintFrameLimit+1)), "/v1/responses", "application/json")
	require.Error(t, err)
}

func TestUserIntelligenceLargeMetadataInNaturalCompletion(t *testing.T) {
	pad := strings.Repeat("x", (1<<20)+1)
	for _, tc := range []struct{ path, body string }{
		{"/v1/responses", `{"status":"completed","output_text":"42","metadata":"` + pad + `"}`},
		{"/v1/messages", `{"type":"message","stop_reason":"end_turn","content":[{"type":"text","text":"42"}],"metadata":"` + pad + `"}`},
		{"/v1/responses", `data: {"type":"response.completed","response":{"status":"completed","output_text":"42","metadata":"` + pad + `"}}` + "\n\n"},
	} {
		a, err := readFingerprintSample(strings.NewReader(tc.body), tc.path, "", 300, nil)
		require.NoError(t, err)
		require.Equal(t, "42", a.Answer)
	}
}

func TestUserIntelligenceResponsesMatchMonitor(t *testing.T) {
	const usage = `{"input_tokens":61,"output_tokens":12,"input_tokens_details":{"cached_tokens":34},"cache_creation_input_tokens":4}`
	const bare = `{"output_text":"42","usage":` + usage + `}`
	const done = "event: response.done\r\ndata: " + `{"response":{"status":"completed","usage":` + usage + `}}` + "\r\n\r\n"
	const delta = `data: {"type":"response.output_text.delta","delta":"4"}` + "\n\n"
	const snapshot = `data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"42"}]}}` + "\n\n"
	const textDone = `data: {"type":"response.output_text.done","text":"42"}` + "\n\n"
	const progress = `data: {"type":"response.in_progress","response":{"usage":` + usage + `}}` + "\n\n"
	const sparse = `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":0,"output_tokens":0}}}` + "\n\n"
	for name, body := range map[string]string{
		"standalone JSON without status":       bare,
		"BOM JSON":                             "\uFEFF" + bare,
		"queued with keepalive":                ": ping\n\ndata: " + `{"type":"response.queued","response":{"status":"queued"}}` + "\n\n" + textDone + done,
		"duplicate success":                    textDone + done + done,
		"structured nontext":                   `data: {"type":"response.extension","delta":{"tokens":1}}` + "\n\n" + textDone + done,
		"event-only done with sparse snapshot": delta + textDone + done,
		"output_item overrides delta":          delta + snapshot + done,
		"usage before sparse terminal":         progress + textDone + sparse,
	} {
		t.Run(name, func(t *testing.T) {
			for _, ct := range []string{"text/event-stream", "application/json", ""} {
				a, err := readIntelligenceResponse(strings.NewReader(body), "/v1/responses", ct)
				require.NoError(t, err, ct)
				require.Equal(t, "42", a.Answer)
				require.Equal(t, int64(61), a.InputTokens)
				require.Equal(t, int64(12), a.OutputTokens)
				require.Equal(t, int64(34), a.CacheReadTokens)
				require.Equal(t, int64(4), a.CacheCreationTokens)
			}
		})
	}
	for name, body := range map[string]string{
		"truncated":               delta + "data: [DONE]\n\n",
		"explicit incomplete":     `{"status":"incomplete","output_text":"42"}`,
		"error with text":         `{"error":{"message":"secret"},"output_text":"42"}`,
		"stream error after text": delta + `data: {"type":"error"}` + "\n\n",
		"large joined event":      "data: " + strings.Repeat("x", fingerprintFrameLimit/2) + "\ndata: " + strings.Repeat("x", fingerprintFrameLimit/2) + "\n\n" + done,
		"large retained stream":   strings.Repeat(": x\n", fingerprintFrameLimit/4) + textDone + done,
	} {
		t.Run(name, func(t *testing.T) {
			a, err := readIntelligenceResponse(strings.NewReader(body), "/v1/responses", "text/event-stream")
			require.Error(t, err)
			require.Empty(t, a.Answer)
		})
	}
}

func TestUserIntelligenceGeminiViaResponses(t *testing.T) {
	k := intelligenceFixture()
	k.Group.Platform = PlatformGemini
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string
			Input []map[string]string
		}
		if r.URL.Path != "/v1/responses" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "gemini-4-neon" || len(body.Input) != 1 || body.Input[0]["content"] != "private challenge" {
			t.Error("unexpected Gemini request")
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"response.output_text.done","text":"42"}`+"\n\n"+`data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":61,"output_tokens":12}}}`+"\n\n")
	}))
	defer upstream.Close()
	s := &UserIntelligenceTestService{endpoint: upstream.URL, client: upstream.Client()}
	reply := s.infer(context.Background(), k, "192.0.2.1", "gemini-4-neon", lmfpd.Challenge{Prompt: "private challenge", ExpectedCount: 300})
	require.Empty(t, reply.Error)
	require.Equal(t, "42", reply.Answer)
	require.Equal(t, int64(12), reply.OutputTokens)
}

func TestUserIntelligenceHistoryIsolation(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	s := &UserIntelligenceTestService{db: db, keys: intelligenceTestKeys{intelligenceFixture()}}
	_, err = s.History(context.Background(), 99, 12)
	require.ErrorIs(t, err, ErrAPIKeyNotFound)
	id := uuid.NewString()
	mock.ExpectQuery("SELECT id,model,kind,status,created_at,deadline_at,finished_at,result FROM user_intelligence_tests WHERE id=\\$1 AND user_id=\\$2 AND api_key_id=\\$3").WithArgs(id, int64(7), int64(12)).WillReturnRows(sqlmock.NewRows([]string{"id", "model", "kind", "status", "created_at", "deadline_at", "finished_at", "result"}))
	_, err = s.Get(context.Background(), 7, 12, id)
	require.ErrorIs(t, err, ErrAPIKeyNotFound)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUserIntelligenceEvidenceDetailAndLedger(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	s := &UserIntelligenceTestService{db: db, keys: intelligenceTestKeys{intelligenceFixture()}}
	now, id := time.Now(), uuid.NewString()
	const result = `{"verdict":"unknown","evidence":{"reference_model":"gpt-6.3-astra","rounds":[{"round":1,"verdict":"unknown","reason":"insufficient_samples","outputs":[]}]}}`
	for _, settled := range []bool{false, true} {
		mock.ExpectQuery("SELECT id,model,kind,status,created_at,deadline_at,finished_at,result FROM user_intelligence_tests WHERE id=\\$1 AND user_id=\\$2 AND api_key_id=\\$3").
			WithArgs(id, int64(7), int64(12)).
			WillReturnRows(sqlmock.NewRows([]string{"id", "model", "kind", "status", "created_at", "deadline_at", "finished_at", "result"}).
				AddRow(id, "gpt-6.3-astra", "fingerprint", "failed", now, now, now, []byte(result)))
		ledger := sqlmock.NewRows([]string{"sum", "input", "output", "cache_read", "cache_creation"})
		if settled {
			ledger.AddRow(0.021, 19, 305, 3, 2)
		} else {
			ledger.AddRow(nil, 0, 0, 0, 0)
		}
		mock.ExpectQuery(`SELECT sum\(u.actual_cost\).*u.user_id=\$2 AND u.api_key_id=\$3.*t.id=\$1 AND t.user_id=\$2 AND t.api_key_id=\$3.*HAVING count.*u.request_id IS NULL`).
			WithArgs(id, int64(7), int64(12)).WillReturnRows(ledger)
		got, err := s.Get(context.Background(), 7, 12, id)
		require.NoError(t, err)
		require.NotNil(t, got.Result.Evidence)
		require.Len(t, got.Result.Evidence.Rounds, 1)
		require.Equal(t, "gpt-6.3-astra", got.Result.Evidence.ReferenceModel)
		if settled {
			require.NotNil(t, got.Result.ActualCost)
			require.Equal(t, 0.021, *got.Result.ActualCost)
			require.Equal(t, int64(19), got.Result.InputTokens)
			require.Equal(t, int64(305), got.Result.OutputTokens)
			require.Equal(t, int64(3), got.Result.CacheReadTokens)
			require.Equal(t, int64(2), got.Result.CacheCreationTokens)
		} else {
			require.Nil(t, got.Result.ActualCost)
		}
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestUserIntelligenceEvidenceOnlyIncludesRequestedIntegers(t *testing.T) {
	got := fingerprintEvidenceOutput("prefix 8 unrelated text 355, 0, 1, 356, 2, 3, 4 suffix", 3)
	require.Equal(t, lmfpd.Output{ExpectedCount: 3, Text: "355 1 2"}, got)
}

func TestUserIntelligenceCappedStream(t *testing.T) {
	for _, platform := range []string{PlatformOpenAI, PlatformAnthropic} {
		t.Run(platform, func(t *testing.T) {
			k := intelligenceFixture()
			k.Group.Platform = platform
			text := strings.Repeat("14 39 ", 150)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				var requestBody map[string]any
				if err := json.NewDecoder(req.Body).Decode(&requestBody); err != nil {
					t.Error(err)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if platform == PlatformAnthropic {
					fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{}}\n\n")
					fmt.Fprintf(w, "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", text)
				} else {
					fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", text)
				}
				w.(http.Flusher).Flush()
				// A well-formed terminal frame never arrives. The completed
				// numbers are enough to stop reading and close the request.
				select {
				case <-req.Context().Done():
				case <-time.After(3 * time.Second):
					t.Error("did not stop at expected count")
				}
			}))
			defer server.Close()
			model := "gpt-6.3-astra"
			if platform == PlatformAnthropic {
				model = "claude-fable-5-2"
			}
			s := &UserIntelligenceTestService{endpoint: server.URL, client: server.Client()}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			got := s.infer(ctx, k, "192.0.2.1", model, lmfpd.Challenge{Prompt: "sample", ExpectedCount: 300})
			require.Empty(t, got.Error)
			require.Len(t, lmfpd.ParseNumbers(got.Answer), 300)
			require.NoError(t, ctx.Err())
		})
	}
}

func TestUserIntelligenceMessagesFingerprint(t *testing.T) {
	k := intelligenceFixture()
	k.Group.Platform = PlatformAnthropic
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model     string
			Messages  []map[string]string
			MaxTokens int `json:"max_tokens"`
		}
		if r.URL.Path != "/v1/messages" || json.NewDecoder(r.Body).Decode(&body) != nil || body.Model != "claude-fable-5-2" || len(body.Messages) != 1 || body.Messages[0]["content"] != "private challenge" {
			t.Error("unexpected message request")
			w.WriteHeader(400)
			return
		}
		if body.MaxTokens != 8192 || r.Header.Get("x-api-key") != k.Key || r.Header.Get("anthropic-version") != "2023-06-01" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected SDK Messages limits or credentials")
		}
		fmt.Fprint(w, `{"type":"message","stop_reason":"end_turn","content":[{"type":"text","text":"numbers"}],"usage":{"input_tokens":50,"output_tokens":100}}`)
	}))
	defer upstream.Close()
	s := &UserIntelligenceTestService{endpoint: upstream.URL, client: upstream.Client()}
	reply := s.infer(context.Background(), k, "192.0.2.1", "claude-fable-5-2", lmfpd.Challenge{Prompt: "private challenge", ExpectedCount: 300})
	require.Empty(t, reply.Error)
	require.Equal(t, "numbers", reply.Answer)
	require.Equal(t, int64(100), reply.OutputTokens)
}

func TestUserIntelligenceAdmissionLimits(t *testing.T) {
	for _, busy := range []bool{true, false} {
		t.Run(fmt.Sprint(busy), func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[{"id":"gpt-6-astra"}]}`) }))
			defer upstream.Close()
			s := &UserIntelligenceTestService{db: db, keys: intelligenceTestKeys{intelligenceFixture()}, endpoint: upstream.URL, client: upstream.Client()}
			mock.ExpectBegin()
			mock.ExpectExec("SELECT pg_advisory_xact_lock").WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectQuery("SELECT EXISTS").WithArgs(int64(7)).WillReturnRows(sqlmock.NewRows([]string{"busy"}).AddRow(busy))
			if !busy {
				mock.ExpectQuery("SELECT count").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(8))
			}
			mock.ExpectRollback()
			_, err = s.Start(context.Background(), 7, 12, "192.0.2.1", "gpt-6-astra")
			require.Error(t, err)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestUserIntelligenceGatewayBillingCorrelation(t *testing.T) {
	gatewayID := uuid.NewString()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NotEqual(t, gatewayID, r.Header.Get("X-Client-Request-ID"))
		w.Header().Set("X-Client-Request-ID", gatewayID)
		fmt.Fprint(w, `{"status":"completed","output_text":"21","usage":{"input_tokens":10,"output_tokens":2}}`)
	}))
	defer upstream.Close()
	s := &UserIntelligenceTestService{endpoint: upstream.URL, client: upstream.Client()}
	answer := s.infer(context.Background(), intelligenceFixture(), "192.0.2.1", "gpt-6-astra", lmfpd.Challenge{Prompt: "test", ExpectedCount: 300})
	require.Empty(t, answer.Error)
	require.Equal(t, gatewayID, answer.RequestID)
}

func TestUserIntelligenceBatchesUseAvailableSlots(t *testing.T) {
	for _, tc := range []struct{ limit, used, want int }{{0, 0, 1}, {1, 0, 1}, {3, 1, 2}, {8, 0, 3}} {
		t.Run(fmt.Sprintf("%d-%d", tc.limit, tc.used), func(t *testing.T) {
			k := intelligenceFixture()
			k.User.Concurrency = tc.limit
			k.CurrentConcurrency = tc.used
			var calls atomic.Int32
			ready := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct{ Input []map[string]string }
				if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.Input) != 1 {
					t.Error("bad challenge")
					return
				}
				prompt := body.Input[0]["content"]
				if int(calls.Add(1)) == tc.want {
					close(ready)
				}
				select {
				case <-ready:
				case <-r.Context().Done():
					return
				}
				if prompt == "one" {
					time.Sleep(5 * time.Millisecond)
				}
				json.NewEncoder(w).Encode(map[string]any{"status": "completed", "output_text": prompt})
			}))
			defer upstream.Close()
			s := &UserIntelligenceTestService{endpoint: upstream.URL, client: upstream.Client()}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			qs := []lmfpd.Challenge{{Prompt: "one", ExpectedCount: 300}, {Prompt: "two", ExpectedCount: 301}, {Prompt: "three", ExpectedCount: 302}}
			got := s.fingerprintBatch(ctx, k, "192.0.2.1", "gpt-6.3-astra", qs)
			require.Len(t, got, tc.want)
			require.Equal(t, tc.want, int(calls.Load()))
			for i, a := range got {
				require.Empty(t, a.Error)
				require.Equal(t, qs[i].Prompt, a.Answer)
			}
		})
	}
}
