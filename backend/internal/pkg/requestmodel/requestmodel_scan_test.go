package requestmodel

import (
	"bytes"
	"fmt"
	"math/rand"
	"mime/multipart"
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"github.com/tidwall/gjson"
)

// Freeze the pre-single-pass JSON traversal as a differential oracle. Multipart
// parsing and route selection are unchanged; keep their original composition.
func legacyScanBodyCandidates(routePath, contentType string, body []byte) []string {
	var topLevel, session []string
	if doc := TrimUTF8BOM(body); LooksLikeJSON(doc) {
		root := gjson.Parse(unsafe.String(unsafe.SliceData(doc), len(doc)))
		root.ForEach(func(key, value gjson.Result) bool {
			if value.Type == gjson.String && strings.EqualFold(key.String(), "model") {
				if trimmed := strings.TrimSpace(value.String()); trimmed != "" {
					topLevel = append(topLevel, strings.Clone(trimmed))
				}
			}
			return true
		})
		root.ForEach(func(key, value gjson.Result) bool {
			if strings.EqualFold(key.String(), "session") {
				value.ForEach(func(key, value gjson.Result) bool {
					if value.Type == gjson.String && strings.EqualFold(key.String(), "model") {
						if trimmed := strings.TrimSpace(value.String()); trimmed != "" {
							session = append(session, strings.Clone(trimmed))
						}
					}
					return true
				})
			}
			return true
		})
	}
	if isMultipartContentType(contentType) {
		models, sessions := multipartModelCandidates(contentType, body)
		topLevel = append(topLevel, models...)
		session = append(session, sessionModelCandidates(sessions)...)
	}
	if IsLiveRequestRoute(routePath) {
		if len(session) > 0 {
			return session
		}
		return topLevel
	}
	if len(topLevel) > 0 {
		return topLevel
	}
	return session
}

func checkScanCandidates(t *testing.T, contentType string, body []byte) {
	t.Helper()
	for _, route := range []string{"", "/v1/messages", "/v1/live", "/live", " /backend-api/codex/realtime/calls "} {
		want := legacyScanBodyCandidates(route, contentType, body)
		got := FromBodyCandidates(route, contentType, body)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("route %q, type %q, body %.512q: got %#v, want %#v", route, contentType, body, got, want)
		}
	}
}

func TestFromBodyCandidatesScanDifferentialEdges(t *testing.T) {
	for _, body := range []string{
		``, `null`, `[]`, `["model",{"model":"array"}]`, `{}`,
		`{"session":{"model":"s1","MODEL":"s2"},"MODEL":"t1","model":"t2","Session":{"Model":"s3"}}`,
		`{"model":" ","session":{"model":" s "}}`,
		`{"model":null,"MODEL":42,"Model":[],"session":null,"SESSION":[{"model":"not-a-member"}]}`,
		`{"mo\u0064el":"escaped-key","se\u0073sion":{"MODEL":"escaped-session"}}`,
		`{"model":" \u2003m\u2003 ","session":{"model":"line\nbreak"}}`,
		`{"session":"{\"model\":\"not-an-object\"}","model":"ok"}`,
		`{"session":{"model":"first"}} {"model":"second-value"}`,
		`{"model":"first","session":{"model":"nested"}`, `{"model":"first",`,
		`{"noise":{"model":"ignore","session":{"model":"ignore"}},"model":"keep"}`,
		"\xef\xbb\xbf{\"session\":{\"model\":\"bom\"}}",
		"{\"model\":\"invalid-utf8-\xff\",\"session\":{\"model\":\"s\"}}",
	} {
		checkScanCandidates(t, "application/json", []byte(body))
		checkScanCandidates(t, "text/plain", []byte(body))
	}
}

func TestFromBodyCandidatesScanDifferentialRandomized(t *testing.T) {
	rng := rand.New(rand.NewSource(20261209))
	keys := []string{`"model"`, `"MODEL"`, `"Model"`, `"mo\u0064el"`, `"session"`, `"SESSION"`, `"se\u0073sion"`, `"noise"`, `"模型"`}
	values := []string{`"m"`, `" m "`, `""`, `" \t "`, `null`, `true`, `42`, `[]`, `["model",{"model":"array"}]`, `{"model":"s1","MODEL":"s2"}`, `{"noise":[1,2,3],"model":"s"}`, `{"model":"\\\"\n\u2003"}`}
	for i := 0; i < 5000; i++ {
		var body strings.Builder
		if i%7 == 0 {
			body.WriteString("\xef\xbb\xbf")
		}
		body.WriteByte('{')
		for j, n := 0, rng.Intn(16); j < n; j++ {
			if j > 0 {
				body.WriteByte(',')
			}
			body.WriteString(keys[rng.Intn(len(keys))])
			body.WriteByte(':')
			body.WriteString(values[rng.Intn(len(values))])
		}
		body.WriteByte('}')
		data := []byte(body.String())
		checkScanCandidates(t, "application/json", data)
		// The middleware has historically accepted gjson's partial scan. Preserve
		// that candidate behavior; full JSON validity remains a separate check.
		if i%3 == 0 {
			checkScanCandidates(t, "application/json", data[:rng.Intn(len(data)+1)])
		}
		if i%5 == 0 && len(data) > 0 {
			data[rng.Intn(len(data))] = byte(rng.Intn(256))
			checkScanCandidates(t, "text/plain", data)
		}
	}
}

func TestFromBodyCandidatesScanMultipartComposition(t *testing.T) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.SetBoundary("candidate-scan-boundary"); err != nil {
		t.Fatal(err)
	}
	for _, field := range [][2]string{{"model", "m1"}, {"session", `{"model":"s1","MODEL":"s2"}`}, {"model", "m2"}, {"session", `{"model":"s3"}`}, {"MODEL", "ignored"}} {
		if err := writer.WriteField(field[0], field[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"", "{\"model\":\"json\",\"session\":{\"model\":\"json-session\"}}\r\n"} {
		data := append([]byte(prefix), body.Bytes()...)
		checkScanCandidates(t, writer.FormDataContentType(), data)
		checkScanCandidates(t, "multipart/form-data; boundary=invalid", data)
	}
}

func TestFromBodyCandidatesScanIndependentStrings(t *testing.T) {
	for _, route := range []string{"/v1/messages", "/v1/live"} {
		body := []byte(`{"model":" top ","MODEL":"escaped\u002dtop","session":{"model":" session ","MODEL":"escaped\u002dsession"}}`)
		got := FromBodyCandidates(route, "application/json", body)
		want := append([]string(nil), legacyScanBodyCandidates(route, "application/json", body)...)
		for i := range body {
			body[i] = 'x'
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("route %q candidates alias the request body: got %#v want %#v", route, got, want)
		}
	}
}

func TestFromBodyCandidatesScanExpectedSemantics(t *testing.T) {
	for _, fixture := range []struct {
		name, body string
		top, live  []string
	}{
		{
			name: "unicode-long-s-session",
			body: `{"ſession":{"MODEL":" long-s "},"SESSION":{"model":"ascii-session"}}`,
			top:  []string{"long-s", "ascii-session"},
			live: []string{"long-s", "ascii-session"},
		},
		{
			name: "separate-order-with-duplicates",
			body: `{"session":{"model":"s1","MODEL":"s2"},"MODEL":"t1","model":"t2","Session":{"Model":"s3"}}`,
			top:  []string{"t1", "t2"},
			live: []string{"s1", "s2", "s3"},
		},
		{
			name: "deep-unrelated-value",
			body: `{"noise":` + strings.Repeat("[", 256) + "0" + strings.Repeat("]", 256) + `,"session":{"model":"live"},"model":"top"}`,
			top:  []string{"top"},
			live: []string{"live"},
		},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			for route, want := range map[string][]string{"/v1/messages": fixture.top, "/v1/live": fixture.live} {
				if got := FromBodyCandidates(route, "application/json", []byte(fixture.body)); !reflect.DeepEqual(got, want) {
					t.Fatalf("route %q: got %#v, want %#v", route, got, want)
				}
			}
		})
	}
}

var candidateScanSink []string

func BenchmarkFromBodyCandidatesScan(b *testing.B) {
	fixtures := []struct{ name, body string }{
		{"Small", `{"session":{"model":"live"},"model":"normal","messages":[{"role":"user","content":"hello"}]}`},
		{"OneMiB", `{"model":"normal","messages":[{"role":"user","content":"` + strings.Repeat("x", 1<<20) + `"}],"session":{"model":"live"}}`},
		{"EightMiB", `{"messages":[{"role":"user","content":"` + strings.Repeat("x", 8<<20) + `"}],"model":"normal","session":{"model":"live"}}`},
		{"NestedSessionMiB", `{"session":{"noise":"` + strings.Repeat("x", 1<<20) + `","model":"live"}}`},
		{"NoModelMiB", `{"input":"` + strings.Repeat("x", 1<<20) + `"}`},
	}
	var many strings.Builder
	many.WriteString(`{"model":"normal"`)
	for i := 0; i < 4096; i++ {
		fmt.Fprintf(&many, ",\"key%d\":{\"values\":[1,2,3]}", i)
	}
	many.WriteString(`,"session":{"model":"live"}}`)
	fixtures = append(fixtures, struct{ name, body string }{"ManyFields", many.String()})
	for _, fixture := range fixtures {
		body := []byte(fixture.body)
		b.Run(fixture.name, func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				candidateScanSink = FromBodyCandidates("/v1/messages", "application/json", body)
			}
		})
	}
}
