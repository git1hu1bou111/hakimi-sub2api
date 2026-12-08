//go:build unit

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Frozen pre-retry commit ordering. The callback's new bool result is
// deliberately ignored, exactly as the old func() callback discarded a busy
// snapshot's outcome. Keep this independent of withResponsesUploadCommit.
func legacyResponsesUploadCommitForTest(ctx context.Context, c *gin.Context, req *http.Request, dropAttemptBody func()) context.Context {
	u, _ := req.Body.(*responsesUpload)
	if u == nil {
		return ctx
	}
	value, _ := c.Get(responsesBodyReleaseKey)
	owner, _ := value.(*responsesBodyRelease)
	if owner == nil || owner.release == nil {
		return ctx
	}
	commit := func() bool {
		if owner.release == nil {
			return true
		}
		if !u.releaseIfWritten() {
			return false
		}
		dropAttemptBody()
		releaseEcho, canRelease := keepCommittedResponsesInstructions(ctx, c)
		owner.releaseEcho = releaseEcho
		if canRelease {
			owner.release()
		}
		owner.release = nil
		return true
	}
	return context.WithValue(ctx, responsesUploadCommitKey{}, commit)
}

type responsesRetryProgressWriter struct {
	*httptest.ResponseRecorder
	secondSeen bool
	second     chan struct{}
	once       sync.Once
}

func (w *responsesRetryProgressWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	if bytes.Contains(p[:n], []byte("second-retry-delta")) {
		w.secondSeen = true
	}
	return n, err
}

func (w *responsesRetryProgressWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *responsesRetryProgressWriter) Flush() {
	w.ResponseRecorder.Flush()
	if w.secondSeen {
		w.once.Do(func() { close(w.second) })
	}
}

func waitResponsesRetrySignal(t *testing.T, ctx context.Context, signal <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-signal:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %s: %v", name, ctx.Err())
	}
}

// Both implementations receive real HTTP/1.1 and HTTP/2 uploads and the same
// two flushed semantic events. The first event finds the snapshot busy; the
// second must admit another full-sized ingress while the first stream is open.
func TestResponsesUploadRetryAdmitsSecondRequestBeforeStreamEnds(t *testing.T) {
	for _, protocol := range []struct {
		name string
		h2   bool
	}{{"http1", false}, {"http2", true}} {
		for _, path := range []struct {
			name        string
			passthrough bool
			guard       int
		}{{"passthrough", true, 0}, {"transformed", false, 0}, {"guarded", false, 10}} {
			var legacySSE string
			var legacyUsage OpenAIUsage
			for _, legacy := range []bool{true, false} {
				version := "retryable"
				if legacy {
					version = "legacy"
				}
				t.Run(protocol.name+"/"+path.name+"/"+version, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					firstDelta, secondDelta, finishStream := make(chan struct{}), make(chan struct{}), make(chan struct{})
					busy, released := make(chan struct{}), make(chan struct{})
					uploaded := make(chan [sha256.Size]byte, 1)
					server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						h := sha256.New()
						if _, err := io.Copy(h, r.Body); err != nil {
							return
						}
						var uploadHash [sha256.Size]byte
						copy(uploadHash[:], h.Sum(nil))
						uploaded <- uploadHash
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = io.WriteString(w, "data: {\"type\":\"response.created\",\"response\":{\"created_at\":1700000000}}\n\n")
						w.(http.Flusher).Flush()
						for _, event := range []struct {
							gate <-chan struct{}
							text string
						}{{firstDelta, "first-retry-delta"}, {secondDelta, "second-retry-delta"}} {
							select {
							case <-event.gate:
							case <-ctx.Done():
								return
							}
							_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\""+event.text+"\"}\n\n")
							w.(http.Flusher).Flush()
						}
						select {
						case <-finishStream:
						case <-ctx.Done():
							return
						}
						_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"created_at\":1700000000,\"status\":\"completed\",\"usage\":{\"output_tokens\":2}}}\n\n")
					}))
					if protocol.h2 {
						server.EnableHTTP2 = true
						server.StartTLS()
					} else {
						server.Start()
					}
					t.Cleanup(func() { cancel(); server.Close() })
					ingressBody := []byte(`{"input":"` + strings.Repeat("a", 4096) + `"}`)
					expectedUpload := sha256.Sum256(ingressBody)
					bodyBytes := int64(len(ingressBody))
					budget := pkghttputil.NewBodyMemoryBudget(bodyBytes)
					ownedCtx, finishIngress := pkghttputil.WithRequestBodyMemoryBudget(ctx, budget)
					defer finishIngress()
					require.NoError(t, pkghttputil.ReserveRequestBodyMemory(ownedCtx, bodyBytes))
					recorder := &responsesRetryProgressWriter{ResponseRecorder: httptest.NewRecorder(), second: make(chan struct{})}
					c, _ := gin.CreateTestContext(recorder)
					c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(ownedCtx)
					preread := pkghttputil.NewPrereadBody(ingressBody)
					c.Request.Body = preread
					c.Request.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(ingressBody)), nil }
					var callbackCalls, dropCalls atomic.Int32
					SetResponsesBodyReleaseRetryable(c, func() bool {
						if callbackCalls.Add(1) == 1 {
							close(busy)
							return false
						}
						ingressBody = nil
						preread.Discard()
						c.Request.Body = http.NoBody
						c.Request.GetBody = nil
						pkghttputil.FinishRequestBodyMemory(ownedCtx)
						close(released)
						return true
					})
					defer SetResponsesBodyRelease(c, nil)
					attemptBody := ingressBody
					req, err := http.NewRequestWithContext(ownedCtx, http.MethodPost, server.URL, bytes.NewReader(attemptBody))
					require.NoError(t, err)
					trackResponsesUpload(c, req, attemptBody)
					resp, err := server.Client().Do(req)
					require.NoError(t, err)
					defer resp.Body.Close()
					select {
					case uploadHash := <-uploaded:
						require.Equal(t, expectedUpload, uploadHash, "upstream must receive the complete, unmodified request")
					case <-ctx.Done():
						t.Fatal("upstream did not receive the upload")
					}
					if protocol.h2 {
						require.Equal(t, 2, resp.ProtoMajor)
					}
					builder := withResponsesUploadCommit
					if legacy {
						builder = legacyResponsesUploadCommitForTest
					}
					streamCtx := builder(ownedCtx, c, req, func() { attemptBody = nil; dropCalls.Add(1) })
					done := make(chan error, 1)
					var streamUsage *OpenAIUsage
					go func() {
						svc := newKeepaliveForwardService(path.guard)
						account := &Account{ID: 1, Platform: PlatformOpenAI}
						var err error
						if path.passthrough {
							var result *openaiStreamingResultPassthrough
							result, err = svc.handleStreamingResponsePassthrough(streamCtx, resp, c, account, time.Now(), "m", "m")
							if result != nil {
								streamUsage = result.usage
							}
						} else {
							var result *openaiStreamingResult
							result, err = svc.handleStreamingResponse(streamCtx, resp, c, account, time.Now(), "m", "m")
							if result != nil {
								streamUsage = result.usage
							}
						}
						done <- err
					}()
					close(firstDelta)
					waitResponsesRetrySignal(t, ctx, busy, "first busy callback")
					require.NotNil(t, ingressBody)
					require.Nil(t, attemptBody)
					u := req.Body.(*responsesUpload)
					u.mu.Lock()
					transportCleared := u.data == nil && u.reader.Len() == 0
					u.mu.Unlock()
					require.True(t, transportCleared)
					probe, finishProbe := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), budget)
					defer finishProbe()
					require.ErrorIs(t, pkghttputil.ReserveRequestBodyMemory(probe, bodyBytes), pkghttputil.ErrRequestBodyMemoryBudget)
					close(secondDelta)
					waitResponsesRetrySignal(t, ctx, recorder.second, "second flushed semantic delta")
					if legacy {
						require.EqualValues(t, 1, callbackCalls.Load())
						require.NotNil(t, ingressBody)
						require.NotEmpty(t, preread.Bytes())
						require.ErrorIs(t, pkghttputil.ReserveRequestBodyMemory(probe, bodyBytes), pkghttputil.ErrRequestBodyMemoryBudget)
					} else {
						waitResponsesRetrySignal(t, ctx, released, "retried ingress release")
						require.EqualValues(t, 2, callbackCalls.Load())
						require.Nil(t, ingressBody)
						require.Nil(t, attemptBody)
						require.Empty(t, preread.Bytes())
						require.Equal(t, http.NoBody, c.Request.Body)
						require.Nil(t, c.Request.GetBody)
						require.NoError(t, pkghttputil.ReserveRequestBodyMemory(probe, bodyBytes))
					}
					require.EqualValues(t, 1, dropCalls.Load())
					select {
					case err := <-done:
						t.Fatalf("first stream ended before budget assertion: %v", err)
					default:
					}
					t.Logf("%s: second-request bytes=%d, admitted-before-first-stream-end=%t, callback_calls=%d, attempt_drops=%d", version, bodyBytes, !legacy, callbackCalls.Load(), dropCalls.Load())
					close(finishStream)
					select {
					case err := <-done:
						require.NoError(t, err)
					case <-ctx.Done():
						t.Fatal("first stream did not finish")
					}
					require.NotNil(t, streamUsage)
					require.Equal(t, 2, streamUsage.OutputTokens)
					responseSSE := recorder.Body.String()
					require.Contains(t, responseSSE, "first-retry-delta")
					require.Contains(t, responseSSE, "second-retry-delta")
					require.Contains(t, responseSSE, "response.completed")
					if legacy {
						legacySSE = responseSSE
						legacyUsage = *streamUsage
					} else {
						require.Equal(t, legacySSE, responseSSE, "release retries must preserve SSE bytes")
						require.Equal(t, legacyUsage, *streamUsage, "release retries must preserve final billing usage")
					}
				})
			}
		}
	}
}

func writtenResponsesRetryRequest(t *testing.T, c *gin.Context, ctx context.Context, body []byte) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(ctx)
	trackResponsesUpload(c, req, body)
	_, err := io.Copy(io.Discard, req.Body)
	require.NoError(t, err)
	httptrace.ContextClientTrace(req.Context()).WroteRequest(httptrace.WroteRequestInfo{})
	return req
}

func TestResponsesUploadRetryableOwnsEchoExactlyOnce(t *testing.T) {
	for _, echo := range []string{"", "null", `"retained instructions"`} {
		t.Run(echo, func(t *testing.T) {
			const limit = int64(1024)
			budget := pkghttputil.NewBodyMemoryBudget(limit)
			ctx, finish := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), budget)
			defer finish()
			require.NoError(t, pkghttputil.ReserveRequestBodyMemory(ctx, limit))
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Set(openAIResponsesInstructionsEchoRestoreKey, echo)
			ingressBody := bytes.Repeat([]byte("a"), int(limit))
			calls, drops := 0, 0
			SetResponsesBodyReleaseRetryable(c, func() bool {
				calls++
				if calls < 3 {
					return false
				}
				ingressBody = nil
				pkghttputil.FinishRequestBodyMemory(ctx)
				return true
			})
			defer SetResponsesBodyRelease(c, nil)
			req := writtenResponsesRetryRequest(t, c, ctx, ingressBody)
			commit := withResponsesUploadCommit(ctx, c, req, func() { drops++ }).Value(responsesUploadCommitKey{}).(func() bool)
			require.False(t, commit())
			require.Equal(t, echo, openAIResponsesInstructionsEchoRestoreValue(c))
			// Even when the prepared echo has no cleanup, the preparation must
			// not run again and clear this newly installed comparison marker.
			c.Set(openAIResponsesClientInstructionsKey, "prepared-once")
			require.False(t, commit())
			comparison, _ := c.Get(openAIResponsesClientInstructionsKey)
			require.Equal(t, "prepared-once", comparison)
			require.True(t, commit())
			require.True(t, commit())
			require.Nil(t, ingressBody)
			require.Equal(t, 3, calls)
			require.Equal(t, 1, drops)
			retained := int64(0)
			if echo != "" && echo != "null" {
				retained = int64(len(echo))
			}
			probe, closeProbe := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), budget)
			defer closeProbe()
			require.NoError(t, pkghttputil.ReserveRequestBodyMemory(probe, limit-retained))
			require.ErrorIs(t, pkghttputil.ReserveRequestBodyMemory(probe, 1), pkghttputil.ErrRequestBodyMemoryBudget)
			SetResponsesBodyRelease(c, nil)
			SetResponsesBodyRelease(c, nil)
			require.NoError(t, pkghttputil.ReserveRequestBodyMemory(probe, retained))
			require.ErrorIs(t, pkghttputil.ReserveRequestBodyMemory(probe, 1), pkghttputil.ErrRequestBodyMemoryBudget)
		})
	}
}

func TestResponsesUploadRetryableEchoTransferRecoversOrCleansUp(t *testing.T) {
	for _, recoverTransfer := range []bool{false, true} {
		name := "canceled-before-recovery"
		if recoverTransfer {
			name = "recovers-on-next-commit"
		}
		t.Run(name, func(t *testing.T) {
			const limit = int64(128)
			const ingressBytes = int64(16)
			budget := pkghttputil.NewBodyMemoryBudget(limit)
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx, finish := pkghttputil.WithRequestBodyMemoryBudget(parent, budget)
			defer finish()
			require.NoError(t, pkghttputil.ReserveRequestBodyMemory(ctx, ingressBytes))
			other, finishOther := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), budget)
			defer finishOther()
			require.NoError(t, pkghttputil.ReserveRequestBodyMemory(other, limit-ingressBytes))
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			const echo = `"an echo larger than the small ingress"`
			c.Set(openAIResponsesInstructionsEchoRestoreKey, echo)
			ingressBody := bytes.Repeat([]byte("a"), int(ingressBytes))
			calls, drops := 0, 0
			SetResponsesBodyReleaseRetryable(c, func() bool {
				calls++
				ingressBody = nil
				pkghttputil.FinishRequestBodyMemory(ctx)
				return true
			})
			defer SetResponsesBodyRelease(c, nil)
			req := writtenResponsesRetryRequest(t, c, ctx, ingressBody)
			commit := withResponsesUploadCommit(ctx, c, req, func() { drops++ }).Value(responsesUploadCommitKey{}).(func() bool)
			for i := 0; i < 3; i++ {
				require.False(t, commit())
				require.Equal(t, echo, openAIResponsesInstructionsEchoRestoreValue(c))
				require.NotNil(t, ingressBody)
				require.Zero(t, calls)
			}
			finishOther()
			if recoverTransfer {
				require.True(t, commit())
				require.True(t, commit())
				require.Equal(t, 1, calls)
				require.Nil(t, ingressBody)
			} else {
				cancel()
				require.False(t, commit())
				require.Zero(t, calls)
				require.NotNil(t, ingressBody)
			}
			require.Equal(t, 1, drops)
			require.Equal(t, echo, openAIResponsesInstructionsEchoRestoreValue(c))
			SetResponsesBodyRelease(c, nil)
			require.Empty(t, openAIResponsesInstructionsEchoRestoreValue(c))
			finish()
			probe, closeProbe := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), budget)
			defer closeProbe()
			require.NoError(t, pkghttputil.ReserveRequestBodyMemory(probe, limit))
			require.ErrorIs(t, pkghttputil.ReserveRequestBodyMemory(probe, 1), pkghttputil.ErrRequestBodyMemoryBudget)
		})
	}
}

func TestResponsesUploadRetryableBusyUntilCanceledCleansUpEcho(t *testing.T) {
	const limit = int64(1024)
	budget := pkghttputil.NewBodyMemoryBudget(limit)
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx, finish := pkghttputil.WithRequestBodyMemoryBudget(parent, budget)
	defer finish()
	require.NoError(t, pkghttputil.ReserveRequestBodyMemory(ctx, limit))
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	const echo = `"kept until forward returns"`
	c.Set(openAIResponsesInstructionsEchoRestoreKey, echo)
	calls, drops := 0, 0
	SetResponsesBodyReleaseRetryable(c, func() bool { calls++; return false })
	defer SetResponsesBodyRelease(c, nil)
	req := writtenResponsesRetryRequest(t, c, ctx, bytes.Repeat([]byte("a"), int(limit)))
	commit := withResponsesUploadCommit(ctx, c, req, func() { drops++ }).Value(responsesUploadCommitKey{}).(func() bool)
	for i := 0; i < 3; i++ {
		require.False(t, commit())
	}
	cancel()
	require.Equal(t, 3, calls)
	require.Equal(t, 1, drops)
	require.Equal(t, echo, openAIResponsesInstructionsEchoRestoreValue(c))
	SetResponsesBodyRelease(c, nil)
	require.Empty(t, openAIResponsesInstructionsEchoRestoreValue(c))
	finish()
	probe, closeProbe := pkghttputil.WithRequestBodyMemoryBudget(context.Background(), budget)
	defer closeProbe()
	require.NoError(t, pkghttputil.ReserveRequestBodyMemory(probe, limit))
	require.ErrorIs(t, pkghttputil.ReserveRequestBodyMemory(probe, 1), pkghttputil.ErrRequestBodyMemoryBudget)
}
