// Package fingerprint scores replies locally with the official Dubias SDK.
// Only its public reference data is embedded. Credentials never go to a scoring service.
package fingerprint

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	"github.com/klauspost/compress/zstd"
)

// Reference release: lmfpd-data@0.0.1797016988390 (December 11, 2026).
//
//go:embed reference/bundle.json
var manifest []byte

//go:embed reference/shared_detector.zst
var compressed []byte

// SDKVersion identifies the implementation used for exported evidence.
const SDKVersion = "v0.2.2"

const Pass = "pass"
const Fail = "fail"
const Unknown = "unknown"

// RequiredSamples is the size of a complete, calibrated round in the SDK.
const RequiredSamples = 3

type Verdict struct {
	Status     string   `json:"status"`
	Reason     string   `json:"reason"`
	Prediction string   `json:"prediction,omitempty"`
	Confidence *float64 `json:"confidence,omitempty"`
}

// Each detection keeps its Bank for all rounds. Publication swaps the whole
// immutable snapshot, including the model list and evidence metadata.
type Bank struct {
	detector *lmfpd.Detector
	ids      map[string]string
	openAI   []string
	builtAt  time.Time
	sha256   string
}

func (b *Bank) BuiltAt() string              { return b.detector.BuiltAt() }
func (b *Bank) SHA256() string               { return b.sha256 }
func (b *Bank) ReferenceID(id string) string { return b.ids[id] }

var current atomic.Pointer[Bank]
var embedded = sync.OnceValues(func() (*Bank, error) {
	m, err := parseManifest(manifest)
	if err != nil {
		return nil, err
	}
	return m.decode(manifest, compressed)
})

// Load is always offline. RunUpdater is started separately by the monitor.
func Load() (*Bank, error) {
	if b := current.Load(); b != nil {
		return b, nil
	}
	return embedded()
}

type referenceFile struct {
	SHA   string   `json:"sha256"`
	Parts []string `json:"parts"`
	Bytes int      `json:"bytes"`
}
type referenceManifest struct {
	Schema         string    `json:"schema"`
	DetectorSchema string    `json:"detector_schema"`
	BuiltAt        time.Time `json:"built_at"`
	Models         []struct {
		ID        string `json:"id"`
		Name      string `json:"display_name"`
		Family    string `json:"family"`
		Responses int    `json:"response_count"`
	} `json:"models"`
	Files map[string]referenceFile `json:"files"`
}

const detectorFile = "shared_detector.bin"
const maxManifest = 256 << 10
const maxCompressed = 16 << 20

func parseManifest(data []byte) (*referenceManifest, error) {
	var m referenceManifest
	if len(data) > maxManifest || json.Unmarshal(data, &m) != nil || m.Schema != "lmfpd-data-v1" || m.DetectorSchema != "shared-detector-v2" || m.BuiltAt.IsZero() || len(m.Models) == 0 {
		return nil, fmt.Errorf("unsupported reference manifest")
	}
	file := m.Files[detectorFile]
	if digest, err := hex.DecodeString(file.SHA); err != nil || len(digest) != sha256.Size || file.Bytes <= 0 || file.Bytes > maxCompressed || len(file.Parts) == 0 || len(file.Parts) > 16 {
		return nil, fmt.Errorf("invalid detector metadata")
	}
	return &m, nil
}

func (m *referenceManifest) decode(manifest, compressed []byte) (bank *Bank, err error) {
	// A damaged remote detector (e.g. invalid matrix dimensions) must never
	// panic the monitor. All checks run before publishing a new snapshot.
	defer func() {
		if recover() != nil {
			bank = nil
			err = fmt.Errorf("invalid detector parameters")
		}
	}()
	file := m.Files[detectorFile]
	if len(compressed) != file.Bytes {
		return nil, fmt.Errorf("reference size mismatch")
	}
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(32<<20))
	if err != nil {
		return nil, err
	}
	defer decoder.Close()
	raw, err := decoder.DecodeAll(compressed, nil)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != file.SHA {
		return nil, fmt.Errorf("reference checksum mismatch")
	}
	// The Go SDK's offline loader accepts a directory; no remote fallback.
	dir, err := os.MkdirTemp("", "sub2api-lmfpd-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if err = os.WriteFile(filepath.Join(dir, "unified_bank.json"), manifest, 0600); err != nil {
		return nil, err
	}
	if err = os.WriteFile(filepath.Join(dir, detectorFile), raw, 0600); err != nil {
		return nil, err
	}
	d, err := lmfpd.Load(context.Background(), lmfpd.LoadOptions{Sources: []string{dir}})
	if err != nil {
		return nil, err
	}

	b := &Bank{detector: d, ids: make(map[string]string, len(m.Models)+1), builtAt: m.BuiltAt, sha256: file.SHA}
	for _, v := range m.Models {
		if v.ID == "" || v.Family == "" || v.Responses <= 0 || b.Supports(v.ID) {
			return nil, fmt.Errorf("invalid or duplicate reference model")
		}
		b.ids[v.ID] = v.ID
		if v.Family == "gpt" {
			b.openAI = append(b.openAI, v.ID)
		}
	}
	for _, v := range m.Models {
		// Only pool these labels while the reference explicitly combines them.
		if v.ID == "gpt-6-astra" && v.Name == "gpt-6-astra/6.1-sol" && !b.Supports("gpt-6.1-sol") {
			b.ids["gpt-6.1-sol"] = v.ID
			b.openAI = append(b.openAI, "gpt-6.1-sol")
		}
	}
	slices.Sort(b.openAI)
	return b, nil
}
func (b *Bank) Supports(id string) bool { return b.ids[id] != "" }

// Accepts checks the SDK's minimum-number rule without ranking a single reply.
// Check each sample before deciding whether the round can be scored.
func (b *Bank) Accepts(output lmfpd.Output) bool {
	a, err := b.detector.Analyze([]lmfpd.Output{output}, true)
	return err == nil && a != nil && a.UsedOutputs == 1
}

func (b *Bank) Score(id string, outputs []lmfpd.Output) Verdict {
	if !b.Supports(id) {
		return Verdict{Status: Unknown, Reason: "no_reference"}
	}
	if len(outputs) < RequiredSamples {
		return Verdict{Status: Unknown, Reason: "insufficient_samples"}
	}
	// Retain SDK trimming of excess numbers. classify also checks the number
	// actually accepted, since a malformed third reply can yield a partial rank.
	a, err := b.detector.Analyze(outputs, false)
	if err != nil {
		return Verdict{Status: Unknown, Reason: "unscorable"}
	}
	return classify(b.ids[id], a)
}

func classify(expected string, a *lmfpd.Analysis) Verdict {
	v := Verdict{Status: Unknown, Reason: "unscorable"}
	if a == nil {
		return v
	}
	if a.UsedOutputs < RequiredSamples || a.Decision == "partial" {
		v.Reason = "insufficient_samples"
		return v
	}
	if a.Decision == "not_model" {
		v.Reason = "not_model"
		return v
	}
	if a.Decision != "scored" || a.Prediction == "" {
		return v
	}
	v.Prediction = a.Prediction
	v.Confidence = a.Probability
	if a.Prediction == expected {
		v.Status = Pass
		v.Reason = "match"
	} else {
		v.Status = Fail
		v.Reason = "mismatch"
	}
	return v
}

// OpenAIModels reports the same reference snapshot used by Load.
func OpenAIModels() []string {
	bank, err := Load()
	if err != nil {
		return nil
	}
	return slices.Clone(bank.openAI)
}
