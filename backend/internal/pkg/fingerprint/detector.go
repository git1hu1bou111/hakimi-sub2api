// Package fingerprint scores replies locally with the upstream LM Fingerpoint Detector.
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

	lmfpd "github.com/Ikaleio/lm-detector/sdk/go"
	"github.com/klauspost/compress/zstd"
)

// Reference release: lmfpd-data@0.0.1797016988390 (December 11, 2026).
//
//go:embed reference/bundle.json
var manifest []byte

//go:embed reference/shared_detector.zst
var compressed []byte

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

type Bank struct {
	detector *lmfpd.Detector
	ids      map[string]string
}

var Load = sync.OnceValues(loadBank)

func loadBank() (*Bank, error) {
	var m struct {
		Models []struct {
			ID   string `json:"id"`
			Name string `json:"display_name"`
		} `json:"models"`
		Files map[string]struct {
			SHA string `json:"sha256"`
		} `json:"files"`
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		return nil, err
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
	if hex.EncodeToString(sum[:]) != m.Files["shared_detector.bin"].SHA {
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
	if err = os.WriteFile(filepath.Join(dir, "shared_detector.bin"), raw, 0600); err != nil {
		return nil, err
	}
	d, err := lmfpd.Load(context.Background(), lmfpd.LoadOptions{Sources: []string{dir}})
	if err != nil {
		return nil, err
	}
	b := &Bank{detector: d, ids: make(map[string]string, len(m.Models)+1)}
	for _, v := range m.Models {
		b.ids[v.ID] = v.ID
		// This bank explicitly pools the two names. Do not infer families from prefixes.
		if v.ID == "gpt-6-astra" && v.Name == "gpt-6-astra/6.1-sol" {
			b.ids["gpt-6.1-sol"] = v.ID
		}
	}
	return b, nil
}

func (b *Bank) Supports(id string) bool { return b.ids[id] != "" }

// Accepts checks the SDK's minimum-number rule without ranking a single reply.
// Check this while a failed question can still use its own retry allowance.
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

// OpenAIModels lists models enrolled in the embedded reference bank for the OpenAI gateway.
func OpenAIModels() []string {
	var ref struct {
		Models []struct {
			ID     string
			Family string
			Name   string `json:"display_name"`
		}
	}
	if json.Unmarshal(manifest, &ref) != nil {
		return nil
	}
	var ids []string
	for _, m := range ref.Models {
		if m.Family == "gpt" {
			ids = append(ids, m.ID)
			if m.ID == "gpt-6-astra" && m.Name == "gpt-6-astra/6.1-sol" {
				ids = append(ids, "gpt-6.1-sol")
			}
		}
	}
	slices.Sort(ids)
	return ids
}
