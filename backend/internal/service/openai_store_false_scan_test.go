package service

import (
	"bytes"
	"fmt"
	"math/rand"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// Frozen pre-optimization implementation: compare exact bytes, changed flag,
// errors, and no-op backing slices rather than merely decoded JSON equivalence.
func assertStoreFalseScanMatchesLegacy(t *testing.T, body []byte, knownStoreFalse bool) {
	t.Helper()
	original := bytes.Clone(body)
	want, wantChanged, wantErr := legacyStoreFalseReasoningReplayForScanTest(body, knownStoreFalse)
	got, changed, err := normalizeOpenAIAPIKeyStoreFalseReasoningReplay(body, knownStoreFalse)
	if changed != wantChanged || (got == nil) != (want == nil) || !bytes.Equal(got, want) || reflect.TypeOf(err) != reflect.TypeOf(wantErr) || fmt.Sprint(err) != fmt.Sprint(wantErr) {
		t.Fatalf("knownStoreFalse=%v input=%q\nchanged=%v want=%v\nerror=%v want=%v\noutput=%q want=%q", knownStoreFalse, body, changed, wantChanged, err, wantErr, got, want)
	}
	if !bytes.Equal(body, original) {
		t.Fatal("normalization mutated its input")
	}
	if !changed && len(body) > 0 && len(got) > 0 && &want[0] == &body[0] && &got[0] != &body[0] {
		t.Fatal("no-op normalization no longer returns the original backing slice")
	}
}

func TestStoreFalseScanMatchesLegacy(t *testing.T) {
	cases := []struct{ name, body string }{
		{"empty", ``}, {"null", `null`}, {"array", `[]`}, {"scalar", `123`},
		{"missing_store", `{"input":[{"type":"reasoning"}]}`},
		{"store_true", `{"store":true,"input":[{"type":"reasoning"}]}`},
		{"store_string", `{"store":"false","input":[{"type":"reasoning"}]}`},
		{"store_null", `{"store":null,"input":[{"type":"reasoning"}]}`},
		{"input_absent", `{"store":false}`}, {"input_null", `{"store":false,"input":null}`},
		{"input_string", `{"store":false,"input":"continue"}`},
		{"input_object", `{"store":false,"input":{"type":"reasoning"}}`},
		{"empty_input", `{"store":false,"input":[]}`},
		{"scalars", `{"store":false,"input":[null,1,"x",[],true,false]}`},
		{"noop_message", `{"store":false,"input":[{"type":"message","id":"msg_1","content":"hi"}]}`},
		{"drop_reasoning", `{"store":false,"input":[{"type":"reasoning","id":"rs_1"}]}`},
		{"reasoning_empty_cipher", `{"store":false,"input":[{"type":"reasoning","encrypted_content":"  "}]}`},
		{"reasoning_null_cipher", `{"store":false,"input":[{"type":"reasoning","encrypted_content":null}]}`},
		{"reasoning_number_cipher", `{"store":false,"input":[{"type":"reasoning","encrypted_content":123}]}`},
		{"reasoning_array_cipher", `{"store":false,"input":[{"type":"reasoning","encrypted_content":[]}]}`},
		{"reasoning_rewrite", ` { "store":false, "input": [ {"type":"reasoning","id":"rs_1","encrypted_content":"cipher","call_id":null,"opaque":9007199254740993} ], "tail":true } `},
		{"reasoning_noop", `{"store":false,"input":[{"type":"reasoning","id":"client","encrypted_content":"cipher","summary":[]}]}`},
		{"reasoning_null_summary", `{"store":false,"input":[{"type":"reasoning","encrypted_content":"cipher","summary":null}]}`},
		{"reasoning_string_summary", `{"store":false,"input":[{"type":"reasoning","encrypted_content":"cipher","summary":"x"}]}`},
		{"reference_drop", `{"store":false,"input":[{"type":"item_reference","id":"rs_1"},{"type":"item_reference","id":"msg_1"}]}`},
		{"non_string_type", `{"store":false,"input":[{"type":null,"id":{}},{"type":3,"id":42}]}`},
		{"object_type", `{"store":false,"input":[{"type":{"x":"reasoning"},"id":"rs_1","encrypted_content":"x"}]}`},
		{"whitespace_type_id", `{"store":false,"input":[{"type":"  reasoning \t","id":"\n rs_1 ","encrypted_content":"cipher","summary":[]}]}`},
		{"unicode_keys", `{"st\u006fre":false,"in\u0070ut":[{"ty\u0070e":"reasoning","\u0069d":"rs_1","encrypted_\u0063ontent":"cipher","sum\u006dary":null}]}`},
		{"unicode_values", `{"store":false,"input":[{"type":"\u0072easoning","id":"\u0072s_1","encrypted_content":"密文😀","content":"你好"}]}`},
		{"nested_duplicate_preserved", `{"store":false,"input":[{"type":"message","content":{"x":1,"x":2}}]}`},
		{"duplicate_unknown_item", `{"store":false,"input":[{"type":"message","other":1,"other":2}]}`},
		{"duplicate_type", `{"store":false,"input":[{"type":"message","type":"reasoning","id":"rs_1"}]}`},
		{"duplicate_escaped_type", `{"store":false,"input":[{"type":"message","ty\u0070e":"reasoning","id":"rs_1"}]}`},
		{"duplicate_cipher", `{"store":false,"input":[{"type":"reasoning","encrypted_content":"cipher","encrypted_content":null}]}`},
		{"duplicate_root", `{"store":false,"input":[{"type":"reasoning"}],"other":1,"other":2}`},
		{"duplicate_input", `{"store":false,"input":[{"type":"reasoning"}],"input":[{"type":"message","content":"keep"}]}`},
		{"duplicate_store", `{"store":false,"store":true,"input":[{"type":"reasoning"}]}`},
		{"truncated", `{"store":false,"input":[{"type":"reasoning"}]`},
		{"trailing_comma", `{"store":false,"input":[{"type":"reasoning",}],}`},
		{"trailing_document", `{"store":false,"input":[{"type":"reasoning"}]} {}`},
		{"invalid_number", `{"store":false,"input":[{"type":"reasoning","x":NaN}]}`},
		{"raw_control", "{\"store\":false,\"input\":[{\"type\":\"reasoning\",\"x\":\"\x01\"}]}"},
		{"invalid_utf8", "{\"store\":false,\"input\":[{\"type\":\"reasoning\",\"encrypted_content\":\"\xff\"}]}"},
	}
	for _, tc := range cases {
		for _, known := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/known=%v", tc.name, known), func(t *testing.T) {
				assertStoreFalseScanMatchesLegacy(t, []byte(tc.body), known)
			})
		}
	}
	for _, typ := range []string{"message", "reasoning", "function_call", "function_call_output", "custom_tool_call", "item_reference", "unknown"} {
		for _, callID := range []string{`null`, `false`, `42`, `""`, `"call_1"`, `[]`, `{}`} {
			body := fmt.Sprintf(`{"store":false,"input":[{"type":%q,"id":"rs_1","encrypted_content":"cipher","summary":[],"call_id":%s}]}`, typ, callID)
			assertStoreFalseScanMatchesLegacy(t, []byte(body), false)
		}
	}
}

func TestStoreFalseScanFieldPermutations(t *testing.T) {
	rng := rand.New(rand.NewSource(881208))
	fields := []string{
		`"type":"reasoning"`, `"type":"message"`, `"type":null`, `"id":"rs_1"`, `"id":"msg_1"`,
		`"encrypted_content":"cipher"`, `"encrypted_content":null`, `"summary":[]`, `"summary":null`,
		`"call_id":"call_1"`, `"call_id":null`, `"ty\u0070e":"item_reference"`, `"unknown":{"k":1,"k":2}`,
	}
	for i := 0; i < 2000; i++ {
		items := make([]string, rng.Intn(5))
		for j := range items {
			parts := make([]string, rng.Intn(14))
			for k := range parts {
				parts[k] = fields[rng.Intn(len(fields))]
			}
			items[j] = "{" + strings.Join(parts, ",") + "}"
		}
		body := []byte(`{"store":false,"input":[` + strings.Join(items, ",") + `]}`)
		assertStoreFalseScanMatchesLegacy(t, body, i%2 == 0)
	}
}

func TestStoreFalseScanLargeFieldPositions(t *testing.T) {
	content := strings.Repeat("long input ", 1<<17)
	for _, fields := range []string{
		fmt.Sprintf(`"content":%q,"type":"message","id":"msg_1"`, content),
		fmt.Sprintf(`"type":"message","id":"msg_1","content":%q`, content),
		fmt.Sprintf(`"content":%q,"type":"reasoning","id":"rs_1","encrypted_content":"cipher","summary":[]`, content),
		fmt.Sprintf(`"type":"reasoning","id":"rs_1","encrypted_content":"cipher","summary":[],"content":%q`, content),
	} {
		assertStoreFalseScanMatchesLegacy(t, []byte(`{"store":false,"input":[{`+fields+`}]}`), false)
	}
}

func TestStoreFalseScanBenchmarkBodiesMatchLegacy(t *testing.T) {
	// Keep the measured benchmark untouched: mirror its inputs here and verify
	// all sizes and field arrangements with the frozen implementation once.
	for _, size := range []int{64, 1024, 1 << 20, 16 << 20} {
		content := strings.Repeat("x", size)
		cases := []struct{ name, body string }{
			{"noop_content_first", fmt.Sprintf(`{"store":false,"input":[{"content":%q,"type":"message","id":"msg_1"}]}`, content)},
			{"noop_content_last", fmt.Sprintf(`{"store":false,"input":[{"type":"message","id":"msg_1","content":%q}]}`, content)},
			{"rewrite_content_first", fmt.Sprintf(`{"store":false,"input":[{"content":%q,"type":"reasoning","id":"rs_1","encrypted_content":"cipher","summary":[]}]}`, content)},
			{"rewrite_content_last", fmt.Sprintf(`{"store":false,"input":[{"type":"reasoning","id":"rs_1","encrypted_content":"cipher","summary":[],"content":%q}]}`, content)},
			{"drop_content_first", fmt.Sprintf(`{"store":false,"input":[{"content":%q,"type":"reasoning"}]}`, content)},
			{"store_true_bypass", fmt.Sprintf(`{"store":true,"input":[{"content":%q,"type":"reasoning"}]}`, content)},
			{"duplicate_fallback", fmt.Sprintf(`{"store":false,"input":[{"content":%q,"type":"message","type":"reasoning"}]}`, content)},
		}
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%d/%s", size, tc.name), func(t *testing.T) {
				assertStoreFalseScanMatchesLegacy(t, []byte(tc.body), false)
			})
		}
	}
}

func FuzzStoreFalseScanMatchesLegacy(f *testing.F) {
	for _, body := range []string{`{}`, `{"store":false,"input":[]}`, `{"store":false,"input":[{"type":"reasoning","id":"rs_1","encrypted_content":"cipher"}]}`, `{"store":false,"input":[{"type":"message","type":"reasoning"}]}`} {
		f.Add([]byte(body), false)
		f.Add([]byte(body), true)
	}
	f.Fuzz(func(t *testing.T, body []byte, knownStoreFalse bool) {
		if len(body) > 1<<20 {
			t.Skip()
		}
		assertStoreFalseScanMatchesLegacy(t, body, knownStoreFalse)
	})
}

func BenchmarkStoreFalseItemScan(b *testing.B) {
	for _, size := range []int{64, 1024, 1 << 20, 16 << 20} {
		content := strings.Repeat("x", size)
		cases := []struct{ name, body string }{
			{"noop_content_first", fmt.Sprintf(`{"store":false,"input":[{"content":%q,"type":"message","id":"msg_1"}]}`, content)},
			{"noop_content_last", fmt.Sprintf(`{"store":false,"input":[{"type":"message","id":"msg_1","content":%q}]}`, content)},
			{"rewrite_content_first", fmt.Sprintf(`{"store":false,"input":[{"content":%q,"type":"reasoning","id":"rs_1","encrypted_content":"cipher","summary":[]}]}`, content)},
			{"rewrite_content_last", fmt.Sprintf(`{"store":false,"input":[{"type":"reasoning","id":"rs_1","encrypted_content":"cipher","summary":[],"content":%q}]}`, content)},
			{"drop_content_first", fmt.Sprintf(`{"store":false,"input":[{"content":%q,"type":"reasoning"}]}`, content)},
			{"store_true_bypass", fmt.Sprintf(`{"store":true,"input":[{"content":%q,"type":"reasoning"}]}`, content)},
			{"duplicate_fallback", fmt.Sprintf(`{"store":false,"input":[{"content":%q,"type":"message","type":"reasoning"}]}`, content)},
		}
		for _, tc := range cases {
			body := []byte(tc.body)
			for _, impl := range []struct {
				name string
				fn   func([]byte, bool) ([]byte, bool, error)
			}{{"legacy", legacyStoreFalseReasoningReplayForScanTest}, {"optimized", normalizeOpenAIAPIKeyStoreFalseReasoningReplay}} {
				b.Run(fmt.Sprintf("%d/%s/%s", size, tc.name, impl.name), func(b *testing.B) {
					b.ReportAllocs()
					b.SetBytes(int64(len(body)))
					for i := 0; i < b.N; i++ {
						out, changed, err := impl.fn(body, false)
						if err != nil {
							b.Fatal(err)
						}
						runtime.KeepAlive(out)
						runtime.KeepAlive(changed)
					}
				})
			}
		}
	}
}

func legacyStoreFalseReasoningReplayForScanTest(body []byte, knownStoreFalse bool) ([]byte, bool, error) {
	if !knownStoreFalse && gjson.GetBytes(body, "store").Type != gjson.False {
		return body, false, nil
	}
	root := parseRawJSONView(body)
	input := root.Get("input")
	if !input.IsArray() {
		return body, false, nil
	}
	if !root.IsObject() || !gjson.ValidBytes(body) || !utf8.Valid(body) || hasDuplicateJSONObjectKeys(root) {
		return normalizeOpenAIAPIKeyStoreFalseReasoningReplayDecoded(body, knownStoreFalse)
	}

	// Only reasoning metadata needs decoding. Keep large image/tool results as
	// slices of the original JSON and copy them once into the final request.
	items := make([]string, 0)
	changed := false
	fallback := false
	var itemErr error
	input.ForEach(func(_, item gjson.Result) bool {
		if !item.IsObject() {
			items = append(items, item.Raw)
			return true
		}
		if hasDuplicateJSONObjectKeys(item) {
			fallback = true
			return false
		}
		typ := strings.TrimSpace(item.Get("type").String())
		id := strings.TrimSpace(item.Get("id").String())
		encrypted := item.Get("encrypted_content")
		if (typ == "reasoning" && (encrypted.Type != gjson.String || strings.TrimSpace(encrypted.Str) == "")) ||
			(typ == "item_reference" && strings.HasPrefix(id, "rs_")) {
			changed = true
			return true
		}
		stripID := typ == "reasoning" && strings.HasPrefix(id, "rs_")
		addSummary := typ == "reasoning" && item.Get("summary").Type == gjson.Null
		stripCallID := shouldStripOpenAIResponsesNonPairCallID(typ) && item.Get("call_id").Exists()
		if !stripID && !addSummary && !stripCallID {
			items = append(items, item.Raw)
			return true
		}
		var decoded map[string]any
		if err := decodeOpenAIJSONUseNumber([]byte(item.Raw), &decoded); err != nil {
			itemErr = err
			return false
		}
		if stripID {
			delete(decoded, "id")
		}
		if addSummary {
			decoded["summary"] = []any{}
		}
		if stripCallID {
			delete(decoded, "call_id")
		}
		encoded, err := marshalOpenAIUpstreamJSON(decoded)
		if err != nil {
			itemErr = err
			return false
		}
		items = append(items, string(encoded))
		changed = true
		return true
	})
	if fallback {
		return normalizeOpenAIAPIKeyStoreFalseReasoningReplayDecoded(body, knownStoreFalse)
	}
	if itemErr != nil {
		return body, false, fmt.Errorf("normalize API-key store=false reasoning replay: %w", itemErr)
	}
	if !changed {
		return body, false, nil
	}
	return replaceOpenAIRawInput(body, input, items), true, nil
}
