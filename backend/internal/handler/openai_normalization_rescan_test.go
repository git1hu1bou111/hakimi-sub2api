//go:build unit

package handler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

type codexRescanFixture struct {
	name string
	body []byte
}

func codexRescanJSON(value any) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}

func codexRescanItem(namespace, name, output string) string {
	return `{"type":"function_call_output","namespace":` + codexRescanJSON(namespace) +
		`,"name":` + codexRescanJSON(name) + `,"output":` + codexRescanJSON(output) + `}`
}

func codexRescanRequest(items ...string) []byte {
	return []byte(`{"model":"gpt-5","input":[` + strings.Join(items, ",") + `]}`)
}

func codexRescanBoundaryFixtures() []codexRescanFixture {
	page := codexRescanItem("agent", "codex_apps_open_page", `{"page_id":null}`)
	text := codexRescanItem("agent", "browser_info", "a tab")
	automation := codexRescanItem("codex_app", "automation_update", `<heartbeat><automation_id>daily</automation_id></heartbeat>`)
	delegation := codexRescanItem("codex_app", "create_thread", delegationEnvelope)
	fixtures := []codexRescanFixture{
		{"nil", nil}, {"empty", []byte{}}, {"scalar", []byte(`42`)}, {"null", []byte(`null`)},
		{"array", []byte(`[1,2]`)}, {"malformed", []byte(`{"input":[`)},
		{"plain", []byte(`{"input":"hello"}`)}, {"wrong_input_type", []byte(`{"input":{"type":"function_call_output"}}`)},
		{"page", codexRescanRequest(page)}, {"text", codexRescanRequest(text)},
		{"automation", codexRescanRequest(automation)}, {"delegation", codexRescanRequest(delegation)},
		{"page_then_automation", codexRescanRequest(page, automation)},
		{"automation_then_page", codexRescanRequest(automation, page)},
		{"page_then_delegation", codexRescanRequest(page, delegation)},
		{"page_and_both_bootstraps", codexRescanRequest(page, automation, delegation)},
		{"trailing_data", append(codexRescanRequest(page), []byte(` true`)...)},
		{"replacement_runes", codexRescanRequest(codexRescanItem("agent", "untrusted_content", "\xff\xfe"))},
		{"invalid_utf8", []byte("{\"input\":[{\"type\":\"function_call_output\",\"namespace\":\"agent\",\"name\":\"untrusted_content\",\"output\":\"\xff\xfe\"}]}")},
		{"duplicate_input", []byte(`{"input":[` + page + `],"input":[` + delegation + `]}`)},
		{"escaped_duplicate_input", []byte(`{"input":[` + page + `],"\u0069nput":[]}`)},
		{"nested_duplicate", []byte(`{"metadata":{"x":0,"x":1},"input":[` + page + `]}`)},
		{"huge_number", []byte(`{"metadata":{"n":1e9999},"input":[` + page + `]}`)},
		{"exact_large_integer", []byte(`{"metadata":{"n":9007199254740993},"input":[` + page + `]}`)},
		{"empty_item", codexRescanRequest(`null`, `1`, `[]`, `{}`, page)},
		{"paired_history", codexRescanRequest(`{"type":"function_call","call_id":"x"}`, `{"type":"function_call_output","call_id":"x","output":"ok"}`, page, delegation)},
		{"unpaired_history", codexRescanRequest(`{"type":"function_call","call_id":"x"}`, `{"type":"function_call_output","output":"ok"}`, page, delegation)},
		{"item_reference", codexRescanRequest(`{"type":"item_reference","id":"x"}`, page, delegation)},
		{"blank_reference", codexRescanRequest(`{"type":"item_reference","id":" "}`, page, delegation)},
		{"built_in_history", codexRescanRequest(`{"type":"computer_call","call_id":"x"}`, page, delegation)},
		{"tool_search_output", codexRescanRequest(`{"type":"tool_search_output","output":"x"}`, page, delegation)},
	}
	for _, id := range []string{`null`, `0`, `false`, `[]`, `{}`, `"real"`, `""`, `" \t\n"`} {
		fixtures = append(fixtures, codexRescanFixture{"call_id_" + id, codexRescanRequest(strings.TrimSuffix(page, "}") + `,"call_id":` + id + `}`)})
	}
	for _, output := range []string{`null`, `1`, `false`, `[]`, `{}`, `""`, `" \t"`} {
		fixtures = append(fixtures, codexRescanFixture{"output_" + output, codexRescanRequest(`{"type":"function_call_output","namespace":"agent","name":"browser_info","output":` + output + `}`)})
	}
	for _, name := range []string{"browser_info", "browser_tabs", "terminal_info", "goal_objective", "untrusted_context", "untrusted_content", "ide_context", "proposed_plan", "thread_hint", "unknown"} {
		for _, output := range []string{"", " \t\n", "context", "Agent name: /root\nFirst context window id: window123\nCurrent context window id: window456"} {
			fixtures = append(fixtures, codexRescanFixture{"text_" + name + "_" + fmt.Sprint(len(output)), codexRescanRequest(codexRescanItem("agent", name, output))})
		}
	}
	for _, snapshot := range []string{`{"page_id":null}`, `{"page_id":"a"}`, `{"page_id":" "}`, `{"page_id":2}`, `{"page_id":null,"page_id":"other"}`, `{"page_id":null,"\u0070age_id":"other"}`, `[]`, `null`, `{"page_id":"\ud800"}`, `{"page_id":"a"} 0`} {
		fixtures = append(fixtures, codexRescanFixture{"snapshot_" + snapshot, codexRescanRequest(codexRescanItem("agent", "codex_apps_open_page", snapshot))})
	}
	for _, part := range []struct{ name, output string }{
		{"codex_apps_selected_page_part_1_of_1", "Companion Page snapshot part 1 of 1:\n" + `{"page_id":null}`},
		{"codex_apps_selected_page_part_1_of_2", "Companion Page snapshot part 1 of 2:\n" + `{"page_id":"a","text":"`},
		{"codex_apps_selected_page_part_2_of_2", "Companion Page snapshot part 2 of 2:\r\n" + `tail"}`},
		{"codex_apps_selected_page_part_2_of_1", "Companion Page snapshot part 2 of 1:\n" + `{"page_id":null}`},
		{"codex_apps_selected_page_part_99999999999999999999_of_99999999999999999999", "chunk"},
		{"codex_apps_selected_page_part_01_of_2", "Companion Page snapshot part 1 of 2:\nchunk"},
	} {
		fixtures = append(fixtures, codexRescanFixture{part.name, codexRescanRequest(codexRescanItem("agent", part.name, part.output))})
	}
	// Both escaped keys and escaped values must take the Unicode fallback.
	for _, replacements := range [][2]string{
		{`"input"`, `"\u0069nput"`}, {`"type"`, `"\u0074ype"`},
		{`function_call_output`, `\u0066unction_call_output`},
		{`codex_apps_open_page`, `codex_apps_open_\u0070age`},
		{`agent`, `\u0061gent`},
	} {
		fixtures = append(fixtures, codexRescanFixture{"escape_" + replacements[0], bytes.ReplaceAll(codexRescanRequest(page), []byte(replacements[0]), []byte(replacements[1]))})
	}
	fixtures = append(fixtures,
		codexRescanFixture{"duplicate_type", codexRescanRequest(strings.Replace(page, `"type":"function_call_output"`, `"type":"message","type":"function_call_output"`, 1))},
		codexRescanFixture{"duplicate_name", codexRescanRequest(strings.Replace(page, `"name":`, `"name":"unknown","name":`, 1))},
		codexRescanFixture{"malformed_escape", []byte(`{"padding":"\uZZZZ","input":[` + page + `]}`)},
		codexRescanFixture{"truncated_escape", []byte(`{"padding":"\u00`)},
		codexRescanFixture{"trailing_backslash", []byte(`{"padding":"\`)},
	)
	return fixtures
}

func assertCodexRescanEquivalent(t *testing.T, body []byte) {
	t.Helper()
	before := append([]byte(nil), body...)
	beforeWasNil := body == nil
	oldBody, newBody := body, body
	legacy := []func([]byte) ([]byte, bool){legacyCodexNormalizeUntrustedContext, legacyCodexNormalizeAutomation, legacyCodexNormalizeDelegation}
	current := []func([]byte) ([]byte, bool){normalizeCodexUntrustedContext, normalizeCodexAutomationBootstrap, normalizeCodexDelegationBootstrap}
	// Repeat on the transformed body, not the original: this also exercises
	// composition and idempotence across body replacement between stages.
	for pass := 0; pass < 2; pass++ {
		for i := range legacy {
			oldResult, oldChanged := legacy[i](oldBody)
			newResult, newChanged := current[i](newBody)
			if oldChanged != newChanged || (oldResult == nil) != (newResult == nil) || !bytes.Equal(oldResult, newResult) {
				t.Fatalf("pass=%d stage=%d changed old=%v new=%v\ninput=%q\nold=%q\nnew=%q", pass, i, oldChanged, newChanged, body, oldResult, newResult)
			}
			if !newChanged && len(newBody) > 0 && &newResult[0] != &newBody[0] {
				t.Fatalf("unchanged stage %d must return its original body", i)
			}
			oldBody, newBody = oldResult, newResult
		}
	}
	if (body == nil) != beforeWasNil || !bytes.Equal(before, body) {
		t.Fatal("normalization mutated its input buffer")
	}
	oldValidation := service.ValidateFunctionCallOutputContextBytes(oldBody)
	newValidation := service.ValidateFunctionCallOutputContextBytes(newBody)
	if fmt.Sprint(oldValidation) != fmt.Sprint(newValidation) {
		t.Fatal("tool-call validation diverged")
	}
}

func TestCodexRescanNilAndEmptyPreserved(t *testing.T) {
	for _, fixture := range []codexRescanFixture{
		{"nil", nil},
		{"empty", []byte{}},
		{"empty_with_capacity", make([]byte, 0, 16)},
	} {
		t.Run(fixture.name, func(t *testing.T) { assertCodexRescanEquivalent(t, fixture.body) })
	}
}

func TestCodexRescanDifferentialBoundaries(t *testing.T) {
	for _, fixture := range codexRescanBoundaryFixtures() {
		t.Run(fixture.name, func(t *testing.T) { assertCodexRescanEquivalent(t, fixture.body) })
	}
}

func TestCodexRescanDifferentialMixedHistory(t *testing.T) {
	rng := rand.New(rand.NewSource(20261208))
	items := []string{
		codexRescanItem("agent", "codex_apps_open_page", `{"page_id":null}`),
		codexRescanItem("agent", "untrusted_content", ""),
		codexRescanItem("agent", "proposed_plan", " \n"),
		codexRescanItem("codex_app", "automation_update", `<heartbeat><automation_id>daily</automation_id></heartbeat>`),
		codexRescanItem("codex_tui", "send_message_to_thread", delegationEnvelope),
		`{"type":"function_call","call_id":"a","arguments":"{}"}`,
		`{"type":"function_call_output","call_id":"a","output":"done"}`,
		`{"type":"function_call_output","call_id":null,"output":"done"}`,
		`{"type":"computer_call","call_id":"b"}`,
		`{"type":"item_reference","id":"a"}`, `{"type":"item_reference"}`,
		`{"type":"function_call_output","namespace":"agent","name":"browser_info","call_id":"real","call_id":"","output":"context"}`,
		`{"type":"message","role":"user","content":"real user input"}`, `null`, `17`,
	}
	for n := 0; n < 1500; n++ {
		selected := make([]string, rng.Intn(6))
		for i := range selected {
			selected[i] = items[rng.Intn(len(items))]
		}
		body := codexRescanRequest(selected...)
		if n%3 == 0 {
			body = bytes.Replace(body, []byte(`"model":`), []byte(`"previous_response_id":"resp_old","model":`), 1)
		}
		if n%5 == 0 {
			body = bytes.ReplaceAll(body, []byte(`function_call_output`), []byte(`function_call_\u006futput`))
		}
		assertCodexRescanEquivalent(t, body)
	}
}

func TestCodexRescanGateMatchesLegacy(t *testing.T) {
	groups := [][]string{
		{"codex_apps_open_page", "codex_apps_selected_page_part_", "browser_info", "browser_tabs", "terminal_info", "goal_objective", "untrusted_context", "untrusted_content", "ide_context", "proposed_plan", "thread_hint"},
		{"automation_update"}, {"create_thread", "send_message_to_thread"}, nil, {""}, {"not-a-tool"},
	}
	for _, fixture := range codexRescanBoundaryFixtures() {
		for _, group := range groups {
			got := mayContainCodexCallOutputCandidate(fixture.body, group...)
			want := legacyCodexMayContainCallOutputCandidate(fixture.body, group...)
			if got != want {
				t.Fatalf("fixture=%s prefixes=%q: got %v, want %v", fixture.name, group, got, want)
			}
		}
	}
}

func TestCodexRescanBenchmarkBodiesMatchLegacy(t *testing.T) {
	for _, fixture := range codexRescanBenchFixtures() {
		t.Run(fixture.name, func(t *testing.T) { assertCodexRescanEquivalent(t, fixture.body) })
	}
}

func FuzzCodexRescanMatchesLegacy(f *testing.F) {
	for _, fixture := range codexRescanBoundaryFixtures() {
		f.Add(fixture.body)
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		if len(body) > 1<<20 {
			t.Skip("limit fuzz case to a 1 MiB request")
		}
		assertCodexRescanEquivalent(t, body)
	})
}

func codexRescanBenchFixtures() []codexRescanFixture {
	large := strings.Repeat("ordinary body text ", (1<<20)/19)
	escaped := strings.Repeat("C:\\workspace\\file.go\n\x1b[32m 中文 café <>&\n", 1<<14)
	tools := `"tools":[{"type":"function","name":"browser_info"},{"type":"function","name":"automation_update"},{"type":"function","name":"create_thread"}],`
	page := func(size int) []byte {
		snapshot := codexRescanJSON(map[string]any{"page_id": "page_1", "document_view": strings.Repeat("snapshot ", size/9)})
		return codexRescanRequest(codexRescanItem("agent", "codex_apps_open_page", snapshot))
	}
	return []codexRescanFixture{
		{"plain_small", []byte(`{"model":"gpt-5","input":"hello"}`)},
		{"plain_1MiB", []byte(`{"padding":` + codexRescanJSON(large) + `,"input":[{"role":"user","content":"hello"}]}`)},
		{"early_ascii_escape_plain_1MiB", []byte(`{"escape":"\u0061","padding":` + codexRescanJSON(large) + `,"input":[{"role":"user","content":"hello"}]}`)},
		{"early_ascii_escape_unrelated_1MiB", []byte(`{"escape":"\u0061","input":[{"type":"function_call_output","name":"unrelated","call_id":"a","output":` + codexRescanJSON(large) + `}]}`)},
		{"late_ascii_escape_unrelated_1MiB", []byte(`{"input":[{"type":"function_call_output","name":"unrelated","call_id":"a","output":` + codexRescanJSON(large) + `}],"escape":"\u0061"}`)},
		{"declared_tools_plain_input_1MiB", []byte(`{` + tools + `"padding":"function_call_output","input":[{"role":"user","content":` + codexRescanJSON(escaped) + `}]}`)},
		{"declared_tools_unrelated_output_1MiB", []byte(`{` + tools + `"input":[{"type":"function_call_output","name":"shell","call_id":"a","output":` + codexRescanJSON(escaped) + `}]}`)},
		{"declared_tools_no_candidate_1MiB", []byte(`{` + tools + `"input":[{"role":"user","content":` + codexRescanJSON(escaped) + `}]}`)},
		{"text_context_64KiB", codexRescanRequest(codexRescanItem("agent", "browser_info", strings.Repeat("text ", (64<<10)/5)))},
		{"page_snapshot_32KiB", page(32 << 10)},
		{"page_snapshot_512KiB", page(512 << 10)},
		{"page_multipart_64KiB", codexRescanRequest(codexRescanItem("agent", "codex_apps_selected_page_part_1_of_2", "Companion Page snapshot part 1 of 2:\n"+strings.Repeat("chunk ", (64<<10)/6)))},
		{"automation", codexRescanRequest(codexRescanItem("codex_app", "automation_update", `<heartbeat><automation_id>daily</automation_id></heartbeat>`))},
		{"delegation", codexRescanRequest(codexRescanItem("codex_app", "create_thread", delegationEnvelope))},
		{"mixed_page_automation", codexRescanRequest(codexRescanItem("agent", "codex_apps_open_page", `{"page_id":null}`), codexRescanItem("codex_app", "automation_update", `<heartbeat><automation_id>daily</automation_id></heartbeat>`))},
	}
}

var codexRescanBenchBody []byte
var codexRescanBenchChanged [3]bool

// Keep the same three production calls, order, and body replacement as the
// HTTP handler. This harness can also be copied unchanged to the baseline tree.
func BenchmarkCodexNormalizationChain(b *testing.B) {
	for _, fixture := range codexRescanBenchFixtures() {
		b.Run(fixture.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(fixture.body)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				body, first := normalizeCodexUntrustedContext(fixture.body)
				body, second := normalizeCodexAutomationBootstrap(body)
				body, third := normalizeCodexDelegationBootstrap(body)
				codexRescanBenchBody, codexRescanBenchChanged = body, [3]bool{first, second, third}
			}
		})
	}
}

// The paired oracle benchmark isolates the patch when a separate baseline
// checkout is inconvenient; release decisions should still use repeated runs.
func BenchmarkCodexNormalizationLegacy(b *testing.B) {
	for _, fixture := range codexRescanBenchFixtures() {
		b.Run(fixture.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(fixture.body)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				body, first := legacyCodexNormalizeUntrustedContext(fixture.body)
				body, second := legacyCodexNormalizeAutomation(body)
				body, third := legacyCodexNormalizeDelegation(body)
				codexRescanBenchBody, codexRescanBenchChanged = body, [3]bool{first, second, third}
			}
		})
	}
}
