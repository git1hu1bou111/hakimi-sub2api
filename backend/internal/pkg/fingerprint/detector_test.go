package fingerprint

import (
	"encoding/json"
	"os"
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
			want := c.want
			if id == "gpt-6.1-sol" {
				want = Fail
			} // The bank reports a distinct top model ID.
			require.Equal(t, want, v.Status)
		}
	}
	require.Equal(t, Unknown, b.Score("not-enrolled", samples["astra"]).Status)
	require.NotEmpty(t, b.Score("gpt-6-astra", samples["astra"][:1]).Prediction)
}
func TestFingerprintVerdictUncertainty(t *testing.T) {
	hi, lo := .995, .89
	for _, c := range []struct {
		decision, pred string
		n              int
		p              *float64
		want           string
	}{
		{"scored", "expected", 3, &hi, Pass}, {"scored", "different", 3, &hi, Fail}, {"scored", "different", 3, &lo, Fail}, {"scored", "different", 3, nil, Fail}, {"partial", "different", 2, nil, Fail}, {"partial", "expected", 1, nil, Pass}, {"scored", "expected", 3, &lo, Pass}, {"not_model", "", 3, nil, Unknown}, {"unscorable", "", 0, nil, Unknown},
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
		p := bank.Score(model, replies[family][:2])
		require.NotEmpty(t, p.Prediction)
		want := Fail
		if p.Prediction == model {
			want = Pass
		}
		require.Equal(t, want, p.Status)
	}
}
