//go:build integration

package repository

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// Evaluate the actual PostgreSQL expression on literals only. No production
// table is required, and a clipped display message cannot affect the verdict.
func TestChannelMonitorV2ErrorClassifierParity(t *testing.T) {
	const query = `SELECT ` + channelMonitorV2ErrorCategorySQL + ` FROM (
		SELECT ` + channelMonitorV2ErrorInputsSQL + `, $7::smallint AS taxonomy_version
		FROM (SELECT $1::text AS error_type, $2::text AS error_owner,
			$3::int AS status_code, $4::int AS upstream_status_code,
			$5::text AS error_message, $6::text AS upstream_error_detail,
			NULL::text AS error_source, NULL::text AS upstream_error_message,
			NULL::text AS error_body) current_error
	) sample`
	for _, tc := range []struct {
		name, message, detail string
		upstream              int
		want                  string
	}{
		{"cn", "gateway error", "该会话已被网络安全策略屏蔽，请开启新会话", 403, "content_policy"},
		{"en", "gateway error", "This session is blocked by cyber-security policy", 403, "content_policy"},
		{"code", "gateway error", `{"error":{"code":"session_blocked_by_cyber_policy"}}`, 403, "content_policy"},
		{"blocked", "access blocked", "", 403, "upstream_forbidden"},
		{"literal underscore", "contentXpolicy", "", 403, "upstream_forbidden"},
		{"auth", "invalid API key", "", 403, "authentication"},
		{"provider", "gateway error", "This session is blocked by cyber-security policy", 503, "upstream_5xx"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := service.ChannelMonitorV2ErrorInput{ErrorOwner: "provider", StatusCode: 502, UpstreamStatusCode: tc.upstream, Message: tc.message + " " + tc.detail}
			require.Equal(t, tc.want, service.ClassifyChannelMonitorV2Error(input))
			check := func(version int, want string) {
				t.Helper()
				var got string
				err := integrationDB.QueryRowContext(context.Background(), query, input.ErrorType, input.ErrorOwner, input.StatusCode, tc.upstream, tc.message, tc.detail, version).Scan(&got)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
			check(service.ChannelMonitorV2TaxonomyVersion, tc.want)
			if tc.want == "content_policy" {
				check(1, "upstream_forbidden")
			}
		})
	}
}
