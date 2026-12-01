//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAnthropicBodyReleaseRequiresSemanticOutputAndCompletedUpload(t *testing.T) {
	for _, name := range []string{"sent", "partial upload", "write failed", "transport replay"} {
		t.Run(name, func(t *testing.T) {
			data := []byte(`{"model":"claude-test","stream":true,"messages":[]}`)
			parsed, err := ParseGatewayRequest(NewRequestBodyRef(data), PlatformAnthropic)
			require.NoError(t, err)
			released, dropped := 0, 0
			parsed.OnStreamBodyCommitted = func() { released++; parsed.Body.Replace(nil) }
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(data))
			ctx := withAnthropicStreamBodyCommit(context.Background(), req, data, parsed, func() { dropped++ })
			if name == "transport replay" {
				r, err := req.GetBody()
				require.NoError(t, err)
				defer r.Close()
			}
			if name == "partial upload" {
				_, err = io.CopyN(io.Discard, req.Body, 1)
			} else {
				_, err = io.Copy(io.Discard, req.Body)
			}
			require.NoError(t, err)
			commitAnthropicStreamBody(ctx, `{"type":"content_block_delta","delta":{"text":"hello"}}`)
			require.Zero(t, released, "reader exhaustion alone is not proof of a completed upload")
			info := httptrace.WroteRequestInfo{}
			if name == "write failed" {
				info.Err = errors.New("write failed")
			}
			httptrace.ContextClientTrace(req.Context()).WroteRequest(info)
			for _, preamble := range []string{"", "[DONE]", `{"type":"ping"}`, `{"type":"message_start"}`, `{"type":"error","error":{"message":"retry"}}`} {
				commitAnthropicStreamBody(ctx, preamble)
			}
			require.Zero(t, released)
			commitAnthropicStreamBody(ctx, `{"type":"content_block_delta","delta":{"text":"hello"}}`)
			if name == "sent" {
				require.Equal(t, 1, released)
				require.Equal(t, 1, dropped)
				require.Empty(t, parsed.Body.Bytes())
				u := req.Body.(*responsesUpload)
				require.Nil(t, u.data)
				require.Zero(t, u.reader.Len())
				_, err = req.GetBody()
				require.ErrorIs(t, err, io.ErrClosedPipe)
				commitAnthropicStreamBody(ctx, `{"type":"message_stop"}`)
				require.Equal(t, 1, released)
			} else {
				require.Zero(t, released)
				require.Zero(t, dropped)
				require.Equal(t, data, parsed.Body.Bytes())
			}
		})
	}
}

type anthropicBodyReleaseHTTPClient struct {
	client *http.Client
	req    *http.Request
}

func (u *anthropicBodyReleaseHTTPClient) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	u.req = req
	return u.client.Do(req)
}

func (u *anthropicBodyReleaseHTTPClient) DoWithTLS(req *http.Request, proxy string, account int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxy, account, concurrency)
}

func TestAnthropicBodyReleaseWhileStreamOpenPreservesWireHashAndUsage(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "http1", true: "http2"}[h2], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			preamble, semantic, released, finish := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			wireHash := make(chan string, 1)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wire, err := io.ReadAll(r.Body)
				if err != nil {
					return
				}
				wireHash <- HashUsageRequestPayload(wire)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":9}}}\n\n")
				w.(http.Flusher).Flush()
				close(preamble)
				select {
				case <-semantic:
				case <-ctx.Done():
					return
				}
				_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-finish:
				case <-ctx.Done():
					return
				}
				_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":3}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			}))
			server.EnableHTTP2 = h2
			server.StartTLS()
			defer server.Close()
			data := []byte(`{"model":"claude-source","stream":true,"speed":"fast","output_config":{"effort":"high"},"messages":[{"role":"user","content":"hello"}]}`)
			parsed, err := ParseGatewayRequest(NewRequestBodyRef(data), PlatformAnthropic)
			require.NoError(t, err)
			originalHash := HashUsageRequestPayload(data)
			acceptedHash := ""
			parsed.OnStreamBodyCommitted = func() {
				acceptedHash = HashUsageRequestPayload(parsed.Body.Bytes())
				parsed.Body.Replace(nil)
				close(released)
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
			account := newAnthropicAPIKeyAccountForTest()
			account.Credentials["base_url"] = server.URL
			account.Credentials["model_mapping"] = map[string]any{"claude-source": "claude-wire"}
			cfg := &config.Config{Security: config.SecurityConfig{URLAllowlist: config.URLAllowlistConfig{Enabled: false}}, Gateway: config.GatewayConfig{MaxLineSize: defaultMaxLineSize}}
			upstream := &anthropicBodyReleaseHTTPClient{client: server.Client()}
			svc := &GatewayService{cfg: cfg, responseHeaderFilter: compileResponseHeaderFilter(cfg), httpUpstream: upstream}
			type outcome struct {
				result *ForwardResult
				err    error
			}
			done := make(chan outcome, 1)
			go func() { result, err := svc.Forward(ctx, c, account, parsed); done <- outcome{result, err} }()
			select {
			case <-preamble:
			case out := <-done:
				t.Fatalf("forward ended early: %v", out.err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			select {
			case <-released:
				t.Fatal("released on preamble")
			default:
			}
			close(semantic)
			select {
			case <-released:
			case out := <-done:
				t.Fatalf("forward ended without release: %v", out.err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			require.Equal(t, <-wireHash, acceptedHash)
			require.NotEqual(t, originalHash, acceptedHash, "billing hash follows model-mapped wire body")
			require.Nil(t, parsed.Body.Bytes())
			require.Equal(t, "fast", parsed.Speed)
			require.Equal(t, "high", parsed.OutputEffort)
			require.Nil(t, upstream.req.Body.(*responsesUpload).data)
			select {
			case <-done:
				t.Fatal("release must precede stream completion")
			default:
			}
			close(finish)
			select {
			case out := <-done:
				require.NoError(t, out.err)
				require.NotNil(t, out.result)
				require.Equal(t, 9, out.result.Usage.InputTokens)
				require.Equal(t, 3, out.result.Usage.OutputTokens)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func TestAnthropicBodyReleaseDoesNotReleaseForUpstreamError(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	data := []byte(`{"model":"claude-test","stream":true,"messages":[]}`)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef(data), PlatformAnthropic)
	require.NoError(t, err)
	released := false
	parsed.OnStreamBodyCommitted = func() { released = true }
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(data))
	ctx := withAnthropicStreamBodyCommit(context.Background(), req, data, parsed, nil)
	_, err = io.Copy(io.Discard, req.Body)
	require.NoError(t, err)
	httptrace.ContextClientTrace(req.Context()).WroteRequest(httptrace.WroteRequestInfo{})
	resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n"))}
	svc := &GatewayService{}
	_, err = svc.handleStreamingResponseAnthropicAPIKeyPassthrough(ctx, resp, c, newAnthropicAPIKeyAccountForTest(), time.Now(), "claude-test")
	require.Error(t, err)
	require.False(t, released)
	require.Equal(t, data, parsed.Body.Bytes())
}

func TestAnthropicBodyReleaseFallsBackAfterInternalRetry(t *testing.T) {
	var calls atomic.Int32
	wireHashes := make(chan string, 2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wire, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		wireHashes <- HashUsageRequestPayload(wire)
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"type":"overloaded_error","message":"busy"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":9}}}\n\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"text\":\"hello\"}}\n\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":3}}\n\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer server.Close()
	data := []byte(`{"model":"claude-test","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	parsed, err := ParseGatewayRequest(NewRequestBodyRef(data), PlatformAnthropic)
	require.NoError(t, err)
	released := false
	parsed.OnStreamBodyCommitted = func() { released = true; parsed.Body.Replace(nil) }
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	account := newAnthropicAPIKeyAccountForTest()
	account.Credentials["base_url"] = server.URL
	account.Credentials["custom_error_codes_enabled"] = true
	account.Credentials["custom_error_codes"] = []any{float64(http.StatusBadRequest)}
	cfg := &config.Config{}
	svc := &GatewayService{cfg: cfg, httpUpstream: &anthropicBodyReleaseHTTPClient{client: server.Client()}, responseHeaderFilter: compileResponseHeaderFilter(cfg)}
	result, err := svc.Forward(context.Background(), c, account, parsed)
	require.NoError(t, err)
	require.Equal(t, int32(2), calls.Load())
	require.False(t, released, "prior transport request might still retain its replay reader")
	require.Equal(t, data, parsed.Body.Bytes())
	require.Equal(t, <-wireHashes, <-wireHashes, "retry must replay the exact original wire body")
	require.Equal(t, 3, result.Usage.OutputTokens)
}
