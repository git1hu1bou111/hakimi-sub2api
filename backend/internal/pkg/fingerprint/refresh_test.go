package fingerprint

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (fn roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func successful(body []byte) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body))}
}

func earlierSnapshot(t *testing.T) *Bank {
	t.Helper()
	first := current.Load()
	t.Cleanup(func() { current.Store(first) })
	b, err := embedded()
	require.NoError(t, err)
	old := *b
	old.sha256 = strings.Repeat("0", 64)
	old.builtAt = b.builtAt.Add(-time.Minute)
	old.openAI = []string{"test-old-model"}
	current.Store(&old)
	return &old
}

func TestReferenceSnapshotAndCache(t *testing.T) {
	old := earlierSnapshot(t)
	pinned, err := Load()
	require.NoError(t, err)
	require.Same(t, old, pinned)
	require.Equal(t, []string{"test-old-model"}, OpenAIModels())
	u := updater{client: referenceClient(), cache: filepath.Join(t.TempDir(), "sub2api", "ref.cache")}
	var requests int
	m, err := parseManifest(manifest)
	require.NoError(t, err)
	parts := m.Files[detectorFile].Parts
	require.Len(t, parts, 2)
	u.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		requests++
		require.Equal(t, http.MethodGet, req.Method)
		require.Empty(t, req.Header.Get("Authorization"))
		switch req.URL.String() {
		case primarySource + "bundle.json":
			// Never follow a redirect to an unrelated origin.
			resp := successful(nil)
			resp.StatusCode = 302
			resp.Header = http.Header{"Location": []string{"https://external.invalid"}}
			return resp, nil
		case mirrorSource + "bundle.json":
			return successful(manifest), nil
		case mirrorSource + "chunks/" + parts[0]:
			return successful(compressed[:len(compressed)/2]), nil
		case mirrorSource + "chunks/" + parts[1]:
			return successful(compressed[len(compressed)/2:]), nil
		default:
			t.Fatalf("unexpected request %s", req.URL.String())
			return nil, nil
		}
	})
	var readers sync.WaitGroup
	for i := 0; i < 8; i++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for n := 0; n < 50; n++ {
				b, e := Load()
				if e != nil || b == nil || len(OpenAIModels()) == 0 {
					t.Error("empty snapshot during refresh")
					return
				}
			}
		}()
	}
	require.NoError(t, u.refresh(context.Background()))
	readers.Wait()
	require.Equal(t, 4, requests)
	fresh, err := Load()
	require.NoError(t, err)
	require.NotSame(t, pinned, fresh)
	require.Equal(t, old.sha256, pinned.SHA256())
	require.Equal(t, m.Files[detectorFile].SHA, fresh.SHA256())
	require.Equal(t, m.BuiltAt, fresh.builtAt)
	require.NotEmpty(t, fresh.BuiltAt())
	require.Equal(t, "gpt-6-astra", fresh.ReferenceID("gpt-6.1-sol"))
	ids := OpenAIModels()
	require.Contains(t, ids, "gpt-6.3-astra")
	ids[0] = "mutated"
	require.NotContains(t, OpenAIModels(), "mutated")
	require.NoError(t, u.refresh(context.Background()))
	require.Equal(t, 6, requests, "unchanged bank should not fetch chunks")
	require.Same(t, fresh, current.Load())
	current.Store(old)
	u.restore()
	require.Equal(t, fresh.SHA256(), current.Load().SHA256())
	current.Store(old)
	require.NoError(t, os.WriteFile(u.cache, append(append([]byte{}, manifest...), []byte("\nbroken")...), 0600))
	u.restore()
	require.Same(t, old, current.Load())
}

func TestReferenceRejectsBadDataWithoutReplacement(t *testing.T) {
	old := earlierSnapshot(t)
	m, err := parseManifest(manifest)
	require.NoError(t, err)
	m2 := *m
	m2.Models = append(m2.Models[:0:0], m.Models...)
	m2.Models[0].ID = "mismatched"
	wrong, err := json.Marshal(&m2)
	require.NoError(t, err)
	_, err = m2.validated(wrong, compressed)
	require.Error(t, err)
	file := m.Files[detectorFile]
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"invalid_schema", []byte("{}")},
		{"oversize", bytes.Repeat([]byte{'x'}, maxManifest+1)},
		{"invalid_chunk", bytes.ReplaceAll(manifest, []byte(file.Parts[0]), []byte("../bad-path"))},
		{"stale", bytes.ReplaceAll(manifest, []byte(m.BuiltAt.Format(time.RFC3339Nano)), []byte(old.builtAt.Format(time.RFC3339Nano)))},
		{"wrong_digest", bytes.ReplaceAll(manifest, []byte(file.SHA), []byte(strings.Repeat("a", 64)))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := updater{client: referenceClient(), cache: filepath.Join(t.TempDir(), "ref.cache")}
			u.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/bundle.json") {
					return successful(tc.body), nil
				}
				if tc.name != "wrong_digest" {
					t.Fatalf("unexpected chunk request %s", req.URL.String())
				}
				if strings.HasSuffix(req.URL.Path, file.Parts[0]) {
					return successful(compressed[:len(compressed)/2]), nil
				}
				return successful(compressed[len(compressed)/2:]), nil
			})
			require.Error(t, u.refresh(context.Background()))
			require.Same(t, old, current.Load())
			require.NoFileExists(t, u.cache)
		})
	}
}
