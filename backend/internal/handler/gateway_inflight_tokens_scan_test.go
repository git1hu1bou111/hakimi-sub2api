package handler

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// Keep the previous implementation as an independent compatibility oracle.
func legacyRequestMaxOutputTokens(body []byte) int {
	for _, path := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens", "generationConfig.maxOutputTokens", "generation_config.max_output_tokens"} {
		if v := gjson.GetBytes(body, path); v.Exists() && v.Type == gjson.Number && v.Int() > 0 {
			return int(v.Int())
		}
	}
	return 0
}

func TestRequestMaxOutputTokensScanCompatibility(t *testing.T) {
	cases := []string{
		``, `null`, `42`, `[]`, `[{"max_tokens":12}]`, `{}`,
		`{"max_tokens":12}`, `{"max_completion_tokens":13}`, `{"max_output_tokens":14}`,
		`{"generationConfig":{"maxOutputTokens":15}}`, `{"generation_config":{"max_output_tokens":16}}`,
		`{"max_output_tokens":30,"max_tokens":10,"max_completion_tokens":20}`,
		`{"max_tokens":null,"max_tokens":99,"max_completion_tokens":20}`,
		`{"max_tokens":-2,"max_completion_tokens":0,"max_output_tokens":3}`,
		`{"max_tokens":"12","max_completion_tokens":false,"max_output_tokens":14}`,
		`{"max_tokens":0.5,"max_output_tokens":14}`, `{"max_tokens":1.75}`,
		`{"max_tokens":9223372036854775807}`, `{"max_tokens":1e100}`, `{"max_tokens":-1e100}`,
		`{"generationConfig":{},"generationConfig":{"maxOutputTokens":17}}`,
		`{"generationConfig":null,"generationConfig":{"maxOutputTokens":17}}`,
		`{"generationConfig":{"maxOutputTokens":null},"generationConfig":{"maxOutputTokens":17}}`,
		`{"generationConfig":{"maxOutputTokens":0,"maxOutputTokens":17},"generation_config":{"max_output_tokens":19}}`,
		`{"max_\u0074okens":12}`, `{"generation\u0043onfig":{"max\u004futputTokens":18}}`,
		`{"irrelevant":{"max_tokens":400},"max_output_tokens":14}`,
		`{"text":"max_tokens\":999","max_output_tokens":14}`,
		`{"max_tokens":12`, `{"max_tokens":12,}`, `{"max_tokens":+12}`,
		`{"max_tokens":12} {"max_tokens":14}`, `{"max_tokens" 12}`, `{"max_tokens":NaN}`,
		"\xef\xbb\xbf{\"max_tokens\":12}", "{\"noise\":\"\xff\",\"max_output_tokens\":14}",
	}
	for i, body := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			got, want := requestMaxOutputTokens([]byte(body)), legacyRequestMaxOutputTokens([]byte(body))
			if got != want {
				t.Fatalf("got %d, want %d for %q", got, want, body)
			}
		})
	}
}

func TestRequestMaxOutputTokensScanPermutations(t *testing.T) {
	rng := rand.New(rand.NewSource(8808))
	fields := []string{
		`"max_tokens":11`, `"max_tokens":null`, `"max_completion_tokens":22`, `"max_output_tokens":33`,
		`"generationConfig":{"maxOutputTokens":44}`, `"generationConfig":{}`,
		`"generation_config":{"max_output_tokens":55}`, `"max_output_tokens":"66"`,
		`"noise":[{"max_tokens":88},"with \\\" escaped content"]`,
	}
	for i := 0; i < 2000; i++ {
		parts := make([]string, rng.Intn(15))
		for j := range parts {
			parts[j] = fields[rng.Intn(len(fields))]
		}
		body := []byte("{" + strings.Join(parts, ",") + "}")
		if got, want := requestMaxOutputTokens(body), legacyRequestMaxOutputTokens(body); got != want {
			t.Fatalf("got %d, want %d for %s", got, want, body)
		}
	}
}

func FuzzRequestMaxOutputTokensScanCompatibility(f *testing.F) {
	for _, seed := range []string{`{}`, `{"max_tokens":12}`, `{"max_tokens":12,}`, `{"generationConfig":{},"generationConfig":{"maxOutputTokens":17}}`} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		if got, want := requestMaxOutputTokens(body), legacyRequestMaxOutputTokens(body); got != want {
			t.Fatalf("got %d, want %d for %q", got, want, body)
		}
	})
}

var requestMaxOutputTokensBenchmarkResult int

func BenchmarkRequestMaxOutputTokensScan(b *testing.B) {
	for _, size := range []int{1024, 1024 * 1024, 16 * 1024 * 1024} {
		payload := strings.Repeat("x", size)
		for _, tc := range []struct{ name, body string }{
			{"missing", `{"input":"` + payload + `"}`},
			{"late_output", `{"input":"` + payload + `","max_output_tokens":123}`},
			{"early_output", `{"max_output_tokens":123,"input":"` + payload + `"}`},
			{"early_max", `{"max_tokens":123,"input":"` + payload + `"}`},
		} {
			body := []byte(tc.body)
			b.Run(fmt.Sprintf("%d/%s", size, tc.name), func(b *testing.B) {
				b.ReportAllocs()
				b.SetBytes(int64(len(body)))
				for i := 0; i < b.N; i++ {
					requestMaxOutputTokensBenchmarkResult = requestMaxOutputTokens(body)
				}
			})
		}
	}
}
