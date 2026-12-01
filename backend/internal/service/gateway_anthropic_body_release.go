package service

import (
	"context"
	"net/http"
	"net/http/httptrace"

	"github.com/tidwall/gjson"
)

type anthropicStreamBodyCommitKey struct{}

// withAnthropicStreamBodyCommit is deliberately limited to the first transport
// attempt of an ingress request. The upload owner also guards HTTP/2's delayed
// Body.Close and transport replay, just like the Responses upload path.
func withAnthropicStreamBodyCommit(ctx context.Context, req *http.Request, data []byte, parsed *ParsedRequest, dropAttemptBody func()) context.Context {
	if req == nil || parsed == nil || parsed.OnStreamBodyCommitted == nil || len(data) == 0 {
		return ctx
	}
	u := &responsesUpload{data: data}
	u.reader.Reset(data)
	trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		u.written.Store(info.Err == nil)
	}}
	*req = *req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	req.Body = u
	req.GetBody = u.getBody
	commit := func() {
		if parsed.OnStreamBodyCommitted == nil || !u.releaseIfWritten() {
			return
		}
		// The callback snapshots the final wire-body hash before emptying the
		// parsed request; scalar billing/session fields remain available.
		if dropAttemptBody != nil {
			dropAttemptBody()
			dropAttemptBody = nil
		}
		release := parsed.OnStreamBodyCommitted
		parsed.OnStreamBodyCommitted = nil
		release()
	}
	return context.WithValue(ctx, anthropicStreamBodyCommitKey{}, commit)
}

// Headers, ping, message_start and error envelopes are not semantic output.
// Invoke this only after a complete event boundary has been written and flushed.
func commitAnthropicStreamBody(ctx context.Context, event string) {
	if !gjson.Valid(event) {
		return
	}
	switch gjson.Get(event, "type").String() {
	case "content_block_start", "content_block_delta", "message_delta", "message_stop":
		if commit, ok := ctx.Value(anthropicStreamBodyCommitKey{}).(func()); ok {
			commit()
		}
	}
}
