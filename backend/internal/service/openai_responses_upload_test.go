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
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestResponsesUploadRequiresSuccessfulWireWriteAndCompleteRead(t *testing.T) {
	for _, test := range []struct {
		name     string
		replay   bool
		partial  bool
		writeErr error
	}{
		{name: "sent"},
		{name: "replayed", replay: true},
		{name: "partial", partial: true},
		{name: "write failed", writeErr: errors.New("write failed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			payload := []byte("upload")
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(payload))
			SetResponsesBodyRelease(c, func() {})
			trackResponsesUpload(c, req, payload)
			committed := 0
			ctx := withResponsesUploadCommit(context.Background(), c, req, func() { committed++ })
			commit := ctx.Value(responsesUploadCommitKey{}).(func() bool)
			if test.replay {
				replay, err := req.GetBody()
				require.NoError(t, err)
				defer replay.Close()
				got, err := io.ReadAll(replay)
				require.NoError(t, err)
				require.Equal(t, payload, got)
			}
			reader := io.Reader(req.Body)
			if test.partial {
				reader = io.LimitReader(reader, 1)
			}
			_, err := io.ReadAll(reader)
			require.NoError(t, err)
			require.False(t, commit())
			httptrace.ContextClientTrace(req.Context()).WroteRequest(httptrace.WroteRequestInfo{Err: test.writeErr})
			if test.name == "sent" {
				require.True(t, commit())
				require.True(t, commit())
				require.Equal(t, 1, committed)
				_, err := req.Body.Read(make([]byte, 1))
				require.ErrorIs(t, err, io.EOF)
				_, err = req.GetBody()
				require.ErrorIs(t, err, io.ErrClosedPipe)
			} else {
				require.False(t, commit())
				require.Zero(t, committed)
			}
			require.NoError(t, req.Body.Close())
		})
	}
}

// Deliver a real HTTP request to an upstream that emits a model delta then
// waits. The callback must run while the reply is still open, on both paths.
func TestResponsesUploadReleasesWhileStreamIsOpen(t *testing.T) {
	for _, test := range []struct {
		name        string
		passthrough bool
		guard       int
		h2          bool
	}{{"passthrough", true, 0, false}, {"transformed", false, 0, false}, {"guarded", false, 10, false}, {"passthrough h2", true, 0, true}, {"guarded h2", false, 10, true}} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			semantic, finish := make(chan struct{}), make(chan struct{})
			preamble, released := make(chan struct{}), make(chan struct{})
			payload := []byte(strings.Repeat("A", 700))
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"type\":\"response.created\"}\n\n")
				w.(http.Flusher).Flush()
				close(preamble)
				select {
				case <-semantic:
				case <-ctx.Done():
					return
				}
				_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n")
				w.(http.Flusher).Flush()
				select {
				case <-finish:
				case <-ctx.Done():
					return
				}
				_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"output_tokens\":1}}}\n\n")
			}))
			if test.h2 {
				server.EnableHTTP2 = true
				server.StartTLS()
			} else {
				server.Start()
			}
			defer server.Close()
			defer cancel()
			c, _ := newKeepaliveForwardContext()
			SetResponsesBodyRelease(c, func() { close(released) })
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, bytes.NewReader(payload))
			require.NoError(t, err)
			trackResponsesUpload(c, req, payload)
			resp, err := server.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			if test.h2 {
				require.Equal(t, 2, resp.ProtoMajor)
			}
			svc := newKeepaliveForwardService(test.guard)
			account := &Account{ID: 1, Platform: PlatformOpenAI}
			streamCtx := withResponsesUploadCommit(ctx, c, req, func() {})
			done := make(chan error, 1)
			go func() {
				var err error
				if test.passthrough {
					_, err = svc.handleStreamingResponsePassthrough(streamCtx, resp, c, account, time.Now(), "m", "m")
				} else {
					_, err = svc.handleStreamingResponse(streamCtx, resp, c, account, time.Now(), "m", "m")
				}
				done <- err
			}()
			<-preamble
			select {
			case <-released:
				t.Fatal("released on metadata")
			default:
			}
			close(semantic)
			select {
			case <-released:
			case err := <-done:
				t.Fatalf("ended before release: %v", err)
			case <-ctx.Done():
				t.Fatal("body still held while stream is open")
			}
			close(finish)
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("stream did not finish")
			}
		})
	}
}

func TestResponsesUploadPreservesPreOutputFailover(t *testing.T) {
	for _, passthrough := range []bool{true, false} {
		c, _ := newKeepaliveForwardContext()
		svc := newKeepaliveForwardService(10)
		released := false
		ctx := context.WithValue(c.Request.Context(), responsesUploadCommitKey{}, func() bool {
			released = true
			return true
		})
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader("data: {\"type\":\"response.created\"}\n\n: ping\n\n")),
		}
		account := &Account{ID: 1, Platform: PlatformOpenAI}
		var err error
		if passthrough {
			_, err = svc.handleStreamingResponsePassthrough(ctx, resp, c, account, time.Now(), "m", "m")
		} else {
			_, err = svc.handleStreamingResponse(ctx, resp, c, account, time.Now(), "m", "m")
		}
		var failover *UpstreamFailoverError
		require.ErrorAs(t, err, &failover)
		require.False(t, released)
	}
}
