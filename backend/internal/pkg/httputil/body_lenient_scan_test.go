package httputil

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// This oracle is the exact pre-optimization implementation at base 175e7fb.
// Keep its byte-state-machine structure independent from the optimized scanner.
func normalizeLenientJSONRequestBodyOracle(ctx context.Context, body []byte, maxNormalizedBytes int64) (requestBodyBuffer, error) {
	if err := ctx.Err(); err != nil {
		return requestBodyBuffer{}, err
	}
	if maxNormalizedBytes <= 0 {
		maxNormalizedBytes = maxDecompressedBodySize
	}

	body = trimUTF8BOM(body)
	if len(body) == 0 {
		return requestBodyBuffer{data: body}, nil
	}
	if int64(len(body)) > maxNormalizedBytes {
		return requestBodyBuffer{}, &http.MaxBytesError{Limit: maxNormalizedBytes}
	}

	normalizedSize := int64(len(body))
	inString := false
	escaped := false
	for _, b := range body {
		if inString && isJSONControlByte(b) {
			if maxNormalizedBytes-normalizedSize < 5 {
				return requestBodyBuffer{}, &http.MaxBytesError{Limit: maxNormalizedBytes}
			}
			normalizedSize += 5
			escaped = false
			continue
		}

		switch {
		case escaped:
			escaped = false
		case inString && b == '\\':
			escaped = true
		case b == '"':
			inString = !inString
		}
	}
	if err := ctx.Err(); err != nil {
		return requestBodyBuffer{}, err
	}
	if normalizedSize == int64(len(body)) {
		return requestBodyBuffer{data: body}, nil
	}
	if err := reserveRequestBodyMemory(ctx, normalizedSize); err != nil {
		return requestBodyBuffer{}, err
	}
	// Allocate once after counting expansion, so escaped control bytes cannot
	// bypass the ingress budget through append's geometric capacity growth.
	out := make([]byte, 0, int(normalizedSize))
	inString, escaped = false, false
	for _, b := range body {
		if inString && isJSONControlByte(b) {
			out = appendJSONUnicodeEscape(out, b)
			escaped = false
			continue
		}
		switch {
		case escaped:
			escaped = false
		case inString && b == '\\':
			escaped = true
		case b == '"':
			inString = !inString
		}
		out = append(out, b)
	}
	if err := ctx.Err(); err != nil {
		releaseRequestBodyMemory(ctx, normalizedSize)
		return requestBodyBuffer{}, err
	}
	return requestBodyBuffer{data: out, charged: normalizedSize}, nil
}

type lenientScanObservation struct {
	data            []byte
	capacity        int
	charged         int64
	aliasOffset     int
	errType         string
	errText         string
	maxBytesLimit   int64
	canceled        bool
	budgetExhausted bool
	contextCalls    int
	budgetUsed      int64
}

type lenientScanOptions struct {
	maxBytes    int64
	budgetBytes int64
	heldBytes   int64
	cancelAt    int
	closed      bool
}

// An Err-call counter exercises every cancellation checkpoint without relying
// on scheduler timing. The original and optimized functions see separate copies.
type lenientScanContext struct {
	context.Context
	cancelAt int
	calls    int
}

func (c *lenientScanContext) Err() error {
	c.calls++
	if c.cancelAt > 0 && c.calls >= c.cancelAt {
		return context.Canceled
	}
	return nil
}

func observeLenientScan(t testing.TB, fn func(context.Context, []byte, int64) (requestBodyBuffer, error), body []byte, options lenientScanOptions) lenientScanObservation {
	t.Helper()
	counted := &lenientScanContext{Context: context.Background(), cancelAt: options.cancelAt}
	var ctx context.Context = counted
	var budget *BodyMemoryBudget
	release := func() {}
	heldBytes := int64(0)
	if options.budgetBytes > 0 {
		budget = NewBodyMemoryBudget(options.budgetBytes)
		ctx, release = WithRequestBodyMemoryBudget(ctx, budget)
		defer release()
		if options.heldBytes > 0 {
			if err := ReserveRequestBodyMemory(ctx, options.heldBytes); err != nil {
				t.Fatalf("reserve existing memory: %v", err)
			}
			heldBytes = options.heldBytes
		}
		if options.closed {
			release()
			heldBytes = 0
		}
	}
	original := bytes.Clone(body)
	out, err := fn(ctx, body, options.maxBytes)
	got := lenientScanObservation{
		data: bytes.Clone(out.data), capacity: cap(out.data), charged: out.charged,
		aliasOffset: -1, contextCalls: counted.calls,
	}
	if !bytes.Equal(body, original) || (body == nil) != (original == nil) {
		t.Fatal("normalization mutated the caller's input")
	}
	if len(out.data) > 0 {
		for i := range body {
			if &out.data[0] == &body[i] {
				got.aliasOffset = i
				break
			}
		}
	}
	if err != nil {
		got.errType, got.errText = fmt.Sprintf("%T", err), err.Error()
		got.canceled = errors.Is(err, context.Canceled)
		got.budgetExhausted = errors.Is(err, ErrRequestBodyMemoryBudget)
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			got.maxBytesLimit = maxErr.Limit
		}
	}
	if budget != nil {
		got.budgetUsed = budget.used
		if budget.used != heldBytes+out.charged {
			t.Fatalf("budget before release = %d, want held %d + charged %d", budget.used, heldBytes, out.charged)
		}
	}
	out.release(ctx)
	if out.data != nil || out.charged != 0 {
		t.Fatal("release did not clear the result")
	}
	if budget != nil {
		if budget.used != heldBytes {
			t.Fatalf("budget after result release = %d, want existing %d", budget.used, heldBytes)
		}
		release()
		if budget.used != 0 || budget.activeReservations != 0 {
			t.Fatalf("reservation leaked: bytes=%d active=%d", budget.used, budget.activeReservations)
		}
	}
	return got
}

func compareLenientScan(t testing.TB, body []byte, options lenientScanOptions) {
	t.Helper()
	want := observeLenientScan(t, normalizeLenientJSONRequestBodyOracle, body, options)
	got := observeLenientScan(t, normalizeLenientJSONRequestBody, body, options)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("body=%q options=%+v\ngot  %+v\nwant %+v", body, options, got, want)
	}
}

func scalarLenientJSONControl(body []byte) int {
	for i, b := range body {
		if b < 0x20 || b == 0x7f {
			return i
		}
	}
	return len(body)
}

func TestLenientJSONControlAllBytesAndBoundaries(t *testing.T) {
	for _, length := range []int{0, 1, 7, 8, 9, 15, 16, 17, 31, 32, 33, 63, 64, 65} {
		for _, fill := range []byte{'a', ' ', '"', '\\', 0x80, 0xa0, 0xff} {
			body := bytes.Repeat([]byte{fill}, length)
			if got := indexLenientJSONControl(body); got != length {
				t.Fatalf("length=%d fill=%x: got %d, want %d", length, fill, got, length)
			}
			for offset := range body {
				for value := 0; value <= 255; value++ {
					body[offset] = byte(value)
					want := scalarLenientJSONControl(body)
					if got := indexLenientJSONControl(body); got != want {
						t.Fatalf("length=%d fill=%x offset=%d value=%x: got %d, want %d", length, fill, offset, value, got, want)
					}
				}
				body[offset] = fill
			}
		}
	}
	// Adjacent byte pairs exercise the carries/borrows in the word masks.
	for pair := 0; pair < 65536; pair++ {
		body := []byte{'a', 'a', 'a', byte(pair), byte(pair >> 8), 'a', 'a', 'a'}
		if got, want := indexLenientJSONControl(body), scalarLenientJSONControl(body); got != want {
			t.Fatalf("pair=%04x: got %d, want %d", pair, got, want)
		}
	}
}

func TestLenientJSONControlRandom(t *testing.T) {
	rng := rand.New(rand.NewSource(20261208))
	for iteration := 0; iteration < 10000; iteration++ {
		body := make([]byte, rng.Intn(2048))
		_, _ = rng.Read(body)
		// Most random raw bytes contain early controls; also cover long
		// stretches of arbitrary high-bit bytes with no delimiter.
		if iteration%2 == 0 {
			for i := range body {
				body[i] |= 0x80
			}
			if len(body) > 0 {
				body[rng.Intn(len(body))] = byte(rng.Intn(256))
			}
		}
		if got, want := indexLenientJSONControl(body), scalarLenientJSONControl(body); got != want {
			t.Fatalf("iteration=%d body=%q: got %d, want %d", iteration, body, got, want)
		}
	}
}

func TestNormalizeLenientScanDifferential(t *testing.T) {
	cases := [][]byte{
		nil, {}, []byte("{}"), []byte("[]"), []byte("null"),
		{0xef, 0xbb, 0xbf}, {0xef, 0xbb, 0xbf, 0xef, 0xbb, 0xbf, '"', '\n', '"'},
		[]byte(`{"x":"ordinary text"}`), []byte("{\n\t\"x\": \"pretty text\"\r\n}"),
		[]byte(`{"x":"中文 日本語 😀 café"}`),
		{'"', 0xc0, 0xaf, 0xff, 0x80, '"'},
		[]byte(" \n\t\r\x00\x7f "), []byte("\"unterminated"), []byte("\"dangling\\"),
		[]byte(`\\"outside backslashes open a string`),
		[]byte(`{"x":"escaped \\ \" quote"}`),
		[]byte("\"\\\n\""), []byte("\"\\\x7f\""),
		[]byte("\"\\\\\n\""), []byte("\"a\"\n\"b\x00c\""),
	}
	for value := 0; value <= 0x7f; value++ {
		if value >= 0x20 && value != 0x7f {
			continue
		}
		for _, offset := range []int{0, 1, 7, 8, 9, 15, 16, 31, 63, 64, 65} {
			for _, prefix := range []string{"", "\\", "\\\\", "\\\""} {
				body := []byte("{\"x\":\"" + strings.Repeat("a", offset) + prefix)
				body = append(body, byte(value))
				body = append(body, []byte(strings.Repeat("b", 65-offset)+"\"}")...)
				cases = append(cases, body)
			}
		}
	}
	for i, body := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			for _, limit := range []int64{-1, 0, 1, int64(len(body)) - 1, int64(len(body)), int64(len(body)) + 4, int64(len(body)) + 5, int64(len(body))*6 + 1} {
				compareLenientScan(t, body, lenientScanOptions{maxBytes: limit})
			}
		})
	}
}

func TestNormalizeLenientScanBudgetAndCancellation(t *testing.T) {
	for _, body := range [][]byte{nil, {}, {0xef, 0xbb, 0xbf}, []byte(`{"x":"plain"}`), []byte("{\"x\":\"a\nb\x7fc\"}")} {
		for _, limit := range []int64{0, 1, int64(len(body)) + 4, int64(len(body))*6 + 1} {
			for _, budget := range []int64{0, 1, 8, 1000} {
				for cancelAt := 0; cancelAt <= 5; cancelAt++ {
					for _, closed := range []bool{false, true} {
						held := int64(0)
						if budget > 7 {
							held = 7
						}
						compareLenientScan(t, body, lenientScanOptions{maxBytes: limit, budgetBytes: budget, heldBytes: held, cancelAt: cancelAt, closed: closed})
					}
				}
			}
		}
	}
}

func TestNormalizeLenientScanRandomDifferential(t *testing.T) {
	rng := rand.New(rand.NewSource(88001208))
	alphabet := []byte("abc \"\\\n\r\t\x00\x7f\x80\xff")
	for iteration := 0; iteration < 10000; iteration++ {
		body := make([]byte, rng.Intn(4096))
		_, _ = rng.Read(body)
		if iteration%2 == 0 {
			for i := range body {
				body[i] = alphabet[rng.Intn(len(alphabet))]
			}
		}
		if iteration%10 == 0 {
			body = append([]byte{0xef, 0xbb, 0xbf}, body...)
		}
		limit := int64(rng.Intn(len(body)*6+2)) - 1
		compareLenientScan(t, body, lenientScanOptions{maxBytes: limit, cancelAt: iteration % 6})
	}
}

func FuzzNormalizeLenientScanDifferential(f *testing.F) {
	for _, body := range [][]byte{nil, {}, []byte(`{"x":"plain"}`), []byte("\"a\\\nb\x7fc\""), {0xef, 0xbb, 0xbf, '"', 0xff, 0, '"'}, []byte("{\n\"x\":\"中文😀\"\n}")} {
		f.Add(body, uint16(0), uint8(0))
		f.Add(body, uint16(len(body)+4), uint8(4))
	}
	f.Fuzz(func(t *testing.T, body []byte, limit uint16, cancelAt uint8) {
		if len(body) > 65536 {
			t.Skip()
		}
		compareLenientScan(t, body, lenientScanOptions{maxBytes: int64(limit), cancelAt: int(cancelAt % 6)})
		if got, want := indexLenientJSONControl(body), scalarLenientJSONControl(body); got != want {
			t.Fatalf("special index got %d want %d", got, want)
		}
	})
}

var benchmarkLenientScanBuffer requestBodyBuffer
var benchmarkLenientScanError error

func BenchmarkNormalizeLenientScan(b *testing.B) {
	cases := []struct {
		name string
		body []byte
	}{
		{"Tiny", []byte(`{"x":"ok"}`)},
		{"Short", []byte(`{"model":"claude","messages":[{"role":"user","content":"Hello, world!"}]}`)},
		{"ASCII64KiB", []byte(`{"x":"` + strings.Repeat("a", 64<<10) + `"}`)},
		{"ASCII1MiB", []byte(`{"x":"` + strings.Repeat("a", 1<<20) + `"}`)},
		{"Unicode64KiB", []byte(`{"x":"` + strings.Repeat("中文😀café", 4096) + `"}`)},
		{"Escaped64KiB", []byte(`{"x":"` + strings.Repeat(`ab\"cd\\`, 8192) + `"}`)},
		{"Pretty64KiB", []byte("\n{\n\t\"x\": \"" + strings.Repeat("a", 64<<10) + "\"\n}\n")},
		{"ManyShortStrings", []byte("[" + strings.Repeat(`"x",`, 16383) + `"x"]`)},
		{"OutsideControls", []byte(strings.Repeat(" \n\t\r\x00\x7f", 10000))},
	}
	for _, offset := range []int{0, 32 << 10, 64 << 10} {
		body := []byte(`{"x":"` + strings.Repeat("a", offset) + "\n" + strings.Repeat("b", (64<<10)-offset) + `"}`)
		cases = append(cases, struct {
			name string
			body []byte
		}{fmt.Sprintf("ControlAt%d", offset), body})
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			for _, impl := range []struct {
				name string
				fn   func(context.Context, []byte, int64) (requestBodyBuffer, error)
			}{
				{"Oracle", normalizeLenientJSONRequestBodyOracle}, {"Optimized", normalizeLenientJSONRequestBody},
			} {
				b.Run(impl.name, func(b *testing.B) {
					b.ReportAllocs()
					b.SetBytes(int64(len(tc.body)))
					ctx := context.Background()
					for b.Loop() {
						benchmarkLenientScanBuffer, benchmarkLenientScanError = impl.fn(ctx, tc.body, 0)
					}
					if benchmarkLenientScanError != nil {
						b.Fatal(benchmarkLenientScanError)
					}
				})
			}
		})
	}
}

func TestLenientJSONControlBorrowChains(t *testing.T) {
	for _, pair := range [][2]byte{{0, 0x20}, {0x1f, 0x20}, {'"', '#'}, {'\\', ']'}, {0x7f, 0x7e}} {
		for prefix := 0; prefix <= 17; prefix++ {
			for tail := 0; tail <= 65; tail++ {
				body := append(bytes.Repeat([]byte{'a'}, prefix), pair[0])
				body = append(body, bytes.Repeat([]byte{pair[1]}, tail)...)
				body = append(body, bytes.Repeat([]byte{0xff}, 17)...)
				if got, want := indexLenientJSONControl(body), scalarLenientJSONControl(body); got != want {
					t.Fatalf("pair=%x prefix=%d tail=%d: got %d, want %d", pair, prefix, tail, got, want)
				}
			}
		}
	}
}

func TestNormalizeLenientScanFastPathBoundaries(t *testing.T) {
	for _, offset := range []int{1015, 1022, 1023, 1024, 1025, 1026, 2047, 2048} {
		for _, head := range []string{"", "\"", "{\"x\":\"", "\xef\xbb\xbf\""} {
			for _, special := range []string{"\"", "\\", "\\\"", "\\\\", "\x00", "\x7f", "\\\n", "\xff"} {
				for _, tail := range []string{"", "a", "\"", "\\\x1f\"", strings.Repeat("a", 1024), strings.Repeat(`"x",`, 256)} {
					body := []byte(head + strings.Repeat("a", offset) + special + tail)
					for _, limit := range []int64{0, int64(len(body)), int64(len(body)) + 4, int64(len(body)) + 5} {
						compareLenientScan(t, body, lenientScanOptions{maxBytes: limit})
					}
				}
			}
		}
	}
}

func TestNormalizeLenientScanLargeBudgetAndCancellation(t *testing.T) {
	bodies := [][]byte{
		[]byte(`{"x":"` + strings.Repeat("a", 2048) + `"}`),
		[]byte(`{"x":"` + strings.Repeat(`\\\"`, 1024) + `"}`),
		[]byte(`{"x":"` + strings.Repeat("中文😀", 256) + `"}`),
		bytes.Repeat([]byte{0xff, 0x80, '"', '\\'}, 512),
		[]byte(`{"x":"` + strings.Repeat("a", 2048) + "\n\"}"),
		[]byte("\n{\"x\":\"" + strings.Repeat("a", 2048) + "\"}"),
	}
	for _, body := range bodies {
		for _, limit := range []int64{0, int64(len(body)) - 1, int64(len(body)), int64(len(body)) + 5} {
			for cancelAt := 0; cancelAt <= 5; cancelAt++ {
				for _, budget := range []int64{0, 1, 10000} {
					compareLenientScan(t, body, lenientScanOptions{maxBytes: limit, cancelAt: cancelAt, budgetBytes: budget})
				}
			}
		}
	}
}

func TestNormalizeLenientScanTrailingOutsideNewline(t *testing.T) {
	body := []byte(`{"x":"` + strings.Repeat("a", 64<<10) + `"}` + "\n")
	for _, limit := range []int64{0, int64(len(body)) - 1, int64(len(body))} {
		for cancelAt := 0; cancelAt <= 3; cancelAt++ {
			compareLenientScan(t, body, lenientScanOptions{maxBytes: limit, budgetBytes: 1, cancelAt: cancelAt})
		}
	}
	got := observeLenientScan(t, normalizeLenientJSONRequestBody, body, lenientScanOptions{maxBytes: int64(len(body)), budgetBytes: 1})
	if got.errType != "" || !bytes.Equal(got.data, body) || got.charged != 0 || got.aliasOffset != 0 {
		t.Fatalf("outside newline must preserve the original bytes and backing slice without a charge: %+v", got)
	}
}

func TestNormalizeLenientScanBenchmarkBodiesMatchLegacy(t *testing.T) {
	// Mirror the frozen benchmark inputs without changing its fixture setup or
	// measurement loop. Every measured shape gets one exact oracle comparison.
	cases := []struct {
		name string
		body []byte
	}{
		{"Tiny", []byte(`{"x":"ok"}`)},
		{"Short", []byte(`{"model":"claude","messages":[{"role":"user","content":"Hello, world!"}]}`)},
		{"ASCII64KiB", []byte(`{"x":"` + strings.Repeat("a", 64<<10) + `"}`)},
		{"ASCII1MiB", []byte(`{"x":"` + strings.Repeat("a", 1<<20) + `"}`)},
		{"Unicode64KiB", []byte(`{"x":"` + strings.Repeat("中文😀café", 4096) + `"}`)},
		{"Escaped64KiB", []byte(`{"x":"` + strings.Repeat(`ab\"cd\\`, 8192) + `"}`)},
		{"Pretty64KiB", []byte("\n{\n\t\"x\": \"" + strings.Repeat("a", 64<<10) + "\"\n}\n")},
		{"ManyShortStrings", []byte("[" + strings.Repeat(`"x",`, 16383) + `"x"]`)},
		{"OutsideControls", []byte(strings.Repeat(" \n\t\r\x00\x7f", 10000))},
	}
	for _, offset := range []int{0, 32 << 10, 64 << 10} {
		body := []byte(`{"x":"` + strings.Repeat("a", offset) + "\n" + strings.Repeat("b", (64<<10)-offset) + `"}`)
		cases = append(cases, struct {
			name string
			body []byte
		}{fmt.Sprintf("ControlAt%d", offset), body})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { compareLenientScan(t, tc.body, lenientScanOptions{}) })
	}
}
