package fingerprint

import (
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	lmfpd "github.com/Ikaleio/lm-detector/sdk/go"
	"github.com/stretchr/testify/require"
)

func TestFingerprintPublishedReplies(t *testing.T) {
	b, err := Load()
	require.NoError(t, err)
	data, err := os.ReadFile("testdata/reference-replies.json")
	require.NoError(t, err)
	var samples map[string][]lmfpd.Output
	require.NoError(t, json.Unmarshal(data, &samples))
	for _, id := range []string{"gpt-6-astra", "gpt-6.1-sol"} {
		for _, c := range []struct{ sample, want string }{{"astra", Pass}, {"other", Fail}} {
			v := b.Score(id, samples[c.sample])
			require.NotNil(t, v.Confidence)
			t.Logf("requested=%s sample=%s status=%s predicted=%s confidence=%.3f", id, c.sample, v.Status, v.Prediction, *v.Confidence)
			// The manifest explicitly pools both labels under gpt-6-astra.
			require.Equal(t, c.want, v.Status)
		}
	}
	require.Equal(t, Unknown, b.Score("not-enrolled", samples["astra"]).Status)
	require.True(t, b.Accepts(samples["astra"][0]))
	require.False(t, b.Accepts(lmfpd.Output{Text: "1 2", ExpectedCount: 300}))
}
func TestFingerprintVerdictUncertainty(t *testing.T) {
	hi, lo := .995, .89
	for _, c := range []struct {
		decision, pred string
		n              int
		p              *float64
		want           string
	}{
		{"scored", "expected", 3, &hi, Pass},
		{"scored", "different", 3, &hi, Fail},
		{"scored", "different", 3, &lo, Fail},
		{"scored", "different", 3, nil, Fail},
		{"partial", "different", 2, nil, Unknown},
		{"partial", "expected", 1, nil, Unknown},
		{"scored", "expected", 2, &hi, Unknown},
		{"scored", "expected", 3, &lo, Pass},
		{"scored", "", 3, &hi, Unknown},
		{"not_model", "", 3, nil, Unknown},
		{"unscorable", "", 0, nil, Unknown},
	} {
		require.Equal(t, c.want, classify("expected", &lmfpd.Analysis{Decision: c.decision, Prediction: c.pred, UsedOutputs: c.n, Probability: c.p}).Status)
	}
}

func TestFingerprint62Reference(t *testing.T) {
	bank, err := Load()
	require.NoError(t, err)
	raw, err := os.ReadFile("testdata/6.2-replies.json")
	require.NoError(t, err)
	var replies map[string][]lmfpd.Output
	require.NoError(t, json.Unmarshal(raw, &replies))
	for _, family := range []string{"sol", "astra"} {
		model := "gpt-6.2-" + family
		require.True(t, bank.Supports(model))
		require.Equal(t, Pass, bank.Score(model, replies[family]).Status)
		for n := 0; n < RequiredSamples; n++ {
			p := bank.Score(model, replies[family][:n])
			require.Equal(t, Unknown, p.Status)
			require.Equal(t, "insufficient_samples", p.Reason)
			require.Empty(t, p.Prediction)
		}
		// Even a full response envelope can have a truncated third reply.
		replies[family][2].Text = "1 2 3"
		p := bank.Score(model, replies[family])
		require.Equal(t, Unknown, p.Status)
		require.Equal(t, "insufficient_samples", p.Reason)
		require.Empty(t, p.Prediction)
	}
}

func TestFullFingerprintMayStillHaveNoPrediction(t *testing.T) {
	bank, err := Load()
	require.NoError(t, err)
	// A completely sorted sequence has plenty of numbers but no model-like
	// variation. A full collection must still respect the SDK's abstention.
	var text strings.Builder
	for n := 1; n <= 300; n++ {
		text.WriteString(strconv.Itoa(n))
		text.WriteByte(' ')
	}
	reply := lmfpd.Output{Text: text.String(), ExpectedCount: 300}
	require.True(t, bank.Accepts(reply))
	v := bank.Score("gpt-6.2-sol", []lmfpd.Output{reply, reply, reply})
	require.Equal(t, Unknown, v.Status)
	require.Equal(t, "not_model", v.Reason)
	require.Empty(t, v.Prediction)
}

func TestFingerprint63AstraReference(t *testing.T) {
	bank, err := Load()
	require.NoError(t, err)
	require.True(t, bank.Supports("gpt-6.3-astra"))
	require.Contains(t, OpenAIModels(), "gpt-6.3-astra")
	require.False(t, bank.Supports("gpt-6.3-sol"))
	data, err := os.ReadFile("testdata/6.2-replies.json")
	require.NoError(t, err)
	var replies map[string][]lmfpd.Output
	require.NoError(t, json.Unmarshal(data, &replies))
	require.Equal(t, Fail, bank.Score("gpt-6.3-astra", replies["astra"]).Status)
}
