//go:build unit

package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type stalledIntelligenceUpstream struct {
	httpUpstreamRecorder
	stallBody bool
	deadline  time.Time
}

func (u *stalledIntelligenceUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	ctx := req.Context()
	var ok bool
	u.deadline, ok = ctx.Deadline()
	if !ok {
		return nil, errors.New("probe reached upstream without a deadline")
	}
	if !u.stallBody {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	reader, writer := io.Pipe()
	go func() {
		<-ctx.Done()
		_ = writer.CloseWithError(ctx.Err())
	}()
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: reader}, nil
}

func TestIntelligenceProbeCancelsStalledUpstream(t *testing.T) {
	for _, tc := range []struct {
		name        string
		passthrough bool
		stallBody   bool
	}{
		{name: "waiting for headers"},
		{name: "reading passthrough response", passthrough: true, stallBody: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &stalledIntelligenceUpstream{stallBody: tc.stallBody}
			gateway := newOpenAIRejectedFieldTestService(nil)
			gateway.httpUpstream = upstream
			probe := NewChannelMonitorIntelligence(nil, nil, nil, nil, nil, "")
			t.Cleanup(probe.Stop)
			probe.accountTest = &AccountTestService{openaiGatewayService: gateway}
			account := newOpenAIRejectedFieldTestAccount()
			account.Extra["openai_passthrough"] = tc.passthrough

			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			wantDeadline, _ := ctx.Deadline()
			point, _ := probe.probeAccountWithKeyOnce(ctx, account, nil, IntelligenceModel)
			require.Equal(t, wantDeadline, upstream.deadline)
			require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
			require.Equal(t, "timeout", point.Detail)
		})
	}
}
