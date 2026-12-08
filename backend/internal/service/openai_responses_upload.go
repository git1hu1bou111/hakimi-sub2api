package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"

	"github.com/gin-gonic/gin"
)

const responsesBodyReleaseKey = "openai_responses_body_release"

type responsesBodyRelease struct {
	release     func() bool
	releaseEcho func()
	attempted   bool
}

// SetResponsesBodyRelease registers the ingress owner's synchronous release for
// one Forward call. Paths that cannot prove upload and semantic commit never call it.
func SetResponsesBodyRelease(c *gin.Context, release func()) {
	if release == nil {
		SetResponsesBodyReleaseRetryable(c, nil)
		return
	}
	SetResponsesBodyReleaseRetryable(c, func() bool {
		release()
		return true
	})
}

// SetResponsesBodyReleaseRetryable registers an ingress owner that may need to
// defer release (for example while a bounded snapshot worker is busy). False
// preserves ownership and retries at a later committed semantic event; true
// means the owner has actually dropped its references and released its budget.
func SetResponsesBodyReleaseRetryable(c *gin.Context, release func() bool) {
	if release == nil {
		value, _ := c.Get(responsesBodyReleaseKey)
		if owner, ok := value.(*responsesBodyRelease); ok && owner.releaseEcho != nil {
			owner.releaseEcho()
		}
		c.Set(responsesBodyReleaseKey, nil)
		return
	}
	c.Set(responsesBodyReleaseKey, &responsesBodyRelease{release: release})
}

// A successful http.Client.Do may return before the transport is finished
// uploading. Keep the request and its replay factory behind the same owner,
// including on transports that retain their http.Request for the response's lifetime.
type responsesUpload struct {
	mu       sync.Mutex
	data     []byte
	reader   bytes.Reader
	closed   bool
	replayed bool
	written  atomic.Bool
}

func (u *responsesUpload) Read(p []byte) (int, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return 0, io.ErrClosedPipe
	}
	return u.reader.Read(p)
}

func (u *responsesUpload) Close() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.closed = true
	return nil
}

func (u *responsesUpload) getBody() (io.ReadCloser, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.data == nil {
		return nil, io.ErrClosedPipe
	}
	// A redirect or transport retry may retain an additional reader. In that
	// case leave the body under normal end-of-handler accounting.
	u.replayed = true
	return io.NopCloser(bytes.NewReader(u.data)), nil
}

func (u *responsesUpload) releaseIfWritten() bool {
	if !u.written.Load() {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	// HTTP/2 may defer Close until the response ends. WroteRequest and
	// the exhausted reader prove delivery to the transport; a later Read
	// still gets EOF. Synchronize Reset with both Read and Close.
	if u.replayed || u.reader.Len() != 0 {
		return false
	}
	u.reader.Reset(nil)
	u.data = nil
	return true
}

func trackResponsesUpload(c *gin.Context, req *http.Request, data []byte) {
	if c == nil {
		return
	}
	value, _ := c.Get(responsesBodyReleaseKey)
	owner, _ := value.(*responsesBodyRelease)
	if owner == nil || owner.attempted || len(data) == 0 {
		return
	}
	owner.attempted = true
	u := &responsesUpload{data: data}
	u.reader.Reset(data)
	trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		u.written.Store(info.Err == nil)
	}}
	*req = *req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
	req.Body = u
	req.GetBody = u.getBody
}

type responsesUploadCommitKey struct{}

// Only the streaming event consumer invokes this function, after a complete
// semantic event has been flushed. No transport callback touches handler state.
func withResponsesUploadCommit(ctx context.Context, c *gin.Context, req *http.Request, dropAttemptBody func()) context.Context {
	u, _ := req.Body.(*responsesUpload)
	if u == nil {
		return ctx
	}
	value, _ := c.Get(responsesBodyReleaseKey)
	owner, _ := value.(*responsesBodyRelease)
	if owner == nil || owner.release == nil {
		return ctx
	}
	uploadReleased := false
	echoPrepared := false
	commit := func() bool {
		if owner.release == nil {
			return true
		}
		if !uploadReleased {
			if !u.releaseIfWritten() {
				return false
			}
			dropAttemptBody()
			uploadReleased = true
		}
		if !echoPrepared {
			releaseEcho, canRelease := keepCommittedResponsesInstructions(ctx, c)
			// A failed detach has already returned its reservation. Retain its
			// cleanup only for Forward exit: running it now would erase the echo
			// needed by the stream. Once detach succeeds, never replace its owner.
			owner.releaseEcho = releaseEcho
			if !canRelease {
				return false
			}
			echoPrepared = true
		}
		if !owner.release() {
			return false
		}
		owner.release = nil
		return true
	}
	return context.WithValue(ctx, responsesUploadCommitKey{}, commit)
}
