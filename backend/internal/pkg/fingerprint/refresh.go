package fingerprint

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
)

// These are Dubias' documented data sources. Use only their public manifests
// and chunks. Never share a model transport, key, user headers or endpoint.
const (
	primarySource = "https://lm.ikale.io/data/"
	mirrorSource  = "https://cdn.jsdmirror.com/npm/lmfpd-data@latest/"
)

var chunkName = regexp.MustCompile(`^shared_detector\.bin\.[a-f0-9]{16,64}\.[0-9]{1,2}\.zst$`)
var updateMu sync.Mutex

type updater struct {
	client *http.Client
	cache  string
}

func referenceClient() *http.Client {
	return &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// RunUpdater is started once by the monitoring service. A failed update
// never evicts the active bank. Reads and ongoing detections do not block.
func RunUpdater(ctx context.Context) {
	if testing.Testing() || ctx.Err() != nil {
		return
	}
	u := updater{client: referenceClient()}
	if home, err := os.UserCacheDir(); err == nil {
		u.cache = filepath.Join(home, "sub2api", "dubias-v1.cache")
	}
	u.restore()
	for ctx.Err() == nil {
		err := u.refresh(ctx)
		if ctx.Err() != nil {
			return
		}
		wait := 24 * time.Hour
		if err != nil {
			slog.Warn("fingerprint: retaining last working reference bank", "error", err)
			wait = time.Hour
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// The SDK's remote loader does not bound reads or verify the advertised
// SHA. Validate the transport and data first, then use its local loader.
func (u updater) refresh(ctx context.Context) error {
	updateMu.Lock()
	defer updateMu.Unlock()
	active, err := Load()
	if err != nil {
		return err
	}
	var failures []error
	for _, source := range []string{primarySource, mirrorSource} {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		next, data, err := u.fetch(ctx, source, active)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", source, err))
			continue
		}
		if next == nil && ctx.Err() == nil {
			slog.Info("fingerprint: reference bank current", "source", source, "built_at", active.BuiltAt(), "sha256", active.SHA256())
		}
		if next != nil && ctx.Err() == nil {
			current.Store(next)
			slog.Info("fingerprint: updated reference bank", "built_at", next.BuiltAt(), "sha256", next.SHA256())
			if u.cache != "" {
				if err := writeCache(u.cache, data); err != nil {
					slog.Warn("fingerprint: cache write failed", "error", err)
				}
			}
		}
		return ctx.Err()
	}
	return errors.Join(failures...)
}

func newer(m *referenceManifest, active *Bank) bool {
	// Embedded release time is a lower bound if the host clock is behind.
	now := time.Now()
	if now.Before(active.builtAt) {
		now = active.builtAt
	}
	return m.BuiltAt.After(active.builtAt) && !m.BuiltAt.After(now.Add(time.Hour))
}

func (u updater) fetch(ctx context.Context, source string, active *Bank) (*Bank, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	raw, err := u.get(ctx, source+"bundle.json", maxManifest)
	if err != nil {
		return nil, nil, err
	}
	m, err := parseManifest(raw)
	if err != nil {
		return nil, nil, err
	}
	file := m.Files[detectorFile]
	if file.SHA == active.sha256 {
		return nil, nil, nil
	}
	if !newer(m, active) {
		return nil, nil, errors.New("stale or future reference bank")
	}
	buf := make([]byte, 0, file.Bytes)
	for _, name := range file.Parts {
		if !chunkName.MatchString(name) {
			return nil, nil, errors.New("invalid detector chunk name")
		}
		part, err := u.get(ctx, source+"chunks/"+name, file.Bytes-len(buf))
		if err != nil {
			return nil, nil, err
		}
		buf = append(buf, part...)
	}
	next, err := m.validated(raw, buf)
	if err != nil {
		return nil, nil, err
	}
	// Compact JSON on a single line followed by the exact compressed detector.
	var cache bytes.Buffer
	if err := json.Compact(&cache, raw); err != nil {
		return nil, nil, err
	}
	cache.WriteByte('\n')
	cache.Write(buf)
	return next, cache.Bytes(), nil
}

func (u updater) get(ctx context.Context, url string, limit int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return boundedRead(resp.Body, limit)
}

func boundedRead(r io.Reader, limit int) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if len(data) > limit {
		return nil, errors.New("reference data exceeds limit")
	}
	return data, err
}

// Exercise the ranker before publication, without sending any model request.
// Alternating halves of the range pass the SDK's non-model sequence filter.
func (m *referenceManifest) validated(raw, compressed []byte) (*Bank, error) {
	b, err := m.decode(raw, compressed)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(b.openAI, "gpt-6.3-astra") {
		return nil, errors.New("reference bank lacks monitored model")
	}
	var outputs []lmfpd.Output
	for j := 0; j < RequiredSamples; j++ {
		var text strings.Builder
		for i := 0; i < 300+j; i++ {
			fmt.Fprintf(&text, "%d ", 1+(i*31+j*5)%120+200*(i%2))
		}
		outputs = append(outputs, lmfpd.Output{Text: text.String(), ExpectedCount: 300 + j})
	}
	a, err := b.detector.Analyze(outputs, false)
	if err != nil || a == nil || a.Decision != "scored" || !b.Supports(a.Prediction) || len(a.Results) != len(m.Models) {
		return nil, errors.New("detector scoring self-check failed")
	}
	for _, r := range a.Results {
		if math.IsNaN(r.Score) || math.IsInf(r.Score, 0) || r.Probability != nil && !(0 <= *r.Probability && *r.Probability <= 1) {
			return nil, errors.New("invalid detector score")
		}
	}
	return b, nil
}

func (u updater) restore() {
	if u.cache == "" {
		return
	}
	updateMu.Lock()
	defer updateMu.Unlock()
	f, err := os.Open(u.cache)
	if err != nil {
		return
	}
	defer f.Close()
	data, err := boundedRead(f, maxManifest+1+maxCompressed)
	if err != nil {
		return
	}
	raw, blob, ok := bytes.Cut(data, []byte{'\n'})
	if !ok {
		return
	}
	m, err := parseManifest(raw)
	if err != nil {
		return
	}
	active, err := Load()
	if err != nil || !newer(m, active) {
		return
	}
	next, err := m.validated(raw, blob)
	if err == nil {
		current.Store(next)
	}
}

func writeCache(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".dubias-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
