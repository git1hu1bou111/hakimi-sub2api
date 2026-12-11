package config

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestClaudeNonstreamKeepaliveConfiguration(t *testing.T) {
	for _, test := range []struct {
		name, value string
		want        int
		invalid     bool
	}{
		{"default", "", 15, false}, {"disabled", "0", 0, false}, {"enabled", "15", 15, false},
		{"too_short", "4", 0, true}, {"too_long", "61", 0, true}, {"negative", "-1", 0, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			resetViperWithJWTSecret(t)
			if test.value != "" {
				t.Setenv("GATEWAY_CLAUDE_NONSTREAM_KEEPALIVE_INTERVAL", test.value)
			}
			cfg, err := Load()
			if test.invalid {
				require.ErrorContains(t, err, "gateway.claude_nonstream_keepalive_interval")
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, cfg.Gateway.ClaudeNonstreamKeepaliveInterval)
		})
	}
}
