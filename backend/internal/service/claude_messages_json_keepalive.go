package service

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const claudeMessagesJSONKeepaliveKey = "claude_messages_json_keepalive"

// claudeMessagesJSONKeepalive flushes JSON-compatible whitespace while a
// non-streaming /v1/messages request is waiting. The final body is still one
// JSON document. A heartbeat commits HTTP 200; late failures remain JSON errors
// and are recorded with their intended status in Ops.
type claudeMessagesJSONKeepalive struct {
	context           *gin.Context
	intendedStatus    int
	businessCommitted bool
	mu                sync.Mutex
	writer            gin.ResponseWriter
	started           bool
	stopped           bool
	bytes             int
	stop              chan struct{}
}

// StartClaudeMessagesJSONKeepalive is called only after validation for a
// non-streaming Claude Messages request. An interval <= 0 preserves old behavior.
// Stop on header access before callers mutate response headers, so the heartbeat
// goroutine never races with response rendering. Heartbeat bytes are excluded
// from Size/Written, preserving account failover and JSON error fallbacks.
func StartClaudeMessagesJSONKeepalive(c *gin.Context, interval time.Duration) func() {
	if c == nil || c.Writer == nil || interval <= 0 {
		return func() {}
	}
	if claudeMessagesJSONKeepaliveFromContext(c) != nil {
		return func() {}
	}
	c.Header("Content-Type", "application/json; charset=utf-8")
	c.Header("Cache-Control", "no-store, no-transform")
	c.Header("X-Accel-Buffering", "no")
	// Keep tiny heartbeats out of downstream compression buffers.
	c.Header("Content-Encoding", "identity")
	originalWriter := c.Writer
	k := &claudeMessagesJSONKeepalive{
		context: c,
		writer:  originalWriter,
		stop:    make(chan struct{}),
	}
	c.Set(claudeMessagesJSONKeepaliveKey, k)
	wrappedWriter := &claudeMessagesJSONKeepaliveWriter{ResponseWriter: originalWriter, k: k}
	c.Writer = wrappedWriter

	var reqDone <-chan struct{}
	if c.Request != nil {
		reqDone = c.Request.Context().Done()
	}
	go func() {
		timer := time.NewTimer(interval)
		defer timer.Stop()
		for {
			select {
			case <-k.stop:
				return
			case <-reqDone:
				return
			case <-timer.C:
			}
			if !k.beat() {
				return
			}
			timer.Reset(interval)
		}
	}()

	// Keep the stopped logical writer for outer panic recovery and middleware.
	// Gin resets c.Writer when the request context is recycled.
	return k.Stop
}

func (k *claudeMessagesJSONKeepalive) beat() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.stopped {
		return false
	}
	if !k.started {
		k.writer.WriteHeader(http.StatusOK)
		k.started = true
	}
	n, err := k.writer.Write([]byte(" \n"))
	k.bytes += n
	if err != nil {
		k.stopped = true
		return false
	}
	k.writer.Flush()
	return true
}

func (k *claudeMessagesJSONKeepalive) Stop() {
	k.mu.Lock()
	k.markStoppedLocked()
	k.mu.Unlock()
}

func (k *claudeMessagesJSONKeepalive) markStoppedLocked() {
	if k.stopped {
		return
	}
	k.stopped = true
	close(k.stop)
}

// StopClaudeMessagesJSONKeepaliveCommitted stops heartbeats and reports whether
// they already committed a 200 response.
func StopClaudeMessagesJSONKeepaliveCommitted(c *gin.Context) bool {
	k := claudeMessagesJSONKeepaliveFromContext(c)
	if k == nil {
		return false
	}
	k.mu.Lock()
	k.markStoppedLocked()
	committed := k.started
	k.mu.Unlock()
	return committed
}

// ClaudeMessagesJSONKeepalivePresent reports whether the response writer belongs
// to a Claude Messages JSON request, including fast responses before the first beat.
func ClaudeMessagesJSONKeepalivePresent(c *gin.Context) bool {
	return claudeMessagesJSONKeepaliveFromContext(c) != nil
}

// ClaudeMessagesJSONKeepaliveAdjustedWrittenSize excludes heartbeat whitespace
// from response-size checks so account retry and failover remain available.
func ClaudeMessagesJSONKeepaliveAdjustedWrittenSize(c *gin.Context) int {
	if c == nil || c.Writer == nil {
		return -1
	}
	k := claudeMessagesJSONKeepaliveFromContext(c)
	if k == nil {
		return c.Writer.Size()
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	size := k.writer.Size()
	if size < 0 {
		return size
	}
	if real := size - k.bytes; real > 0 {
		return real
	}
	return -1
}

func claudeMessagesJSONKeepaliveFromContext(c *gin.Context) *claudeMessagesJSONKeepalive {
	if c == nil {
		return nil
	}
	value, ok := c.Get(claudeMessagesJSONKeepaliveKey)
	if !ok {
		return nil
	}
	k, _ := value.(*claudeMessagesJSONKeepalive)
	return k
}

type claudeMessagesJSONKeepaliveWriter struct {
	gin.ResponseWriter
	k *claudeMessagesJSONKeepalive
}

func (w *claudeMessagesJSONKeepaliveWriter) suspend() {
	if w.k != nil {
		w.k.Stop()
	}
}

func (w *claudeMessagesJSONKeepaliveWriter) Header() http.Header {
	w.suspend()
	if w.ResponseWriter == nil {
		return http.Header{}
	}
	return w.ResponseWriter.Header()
}

func (w *claudeMessagesJSONKeepaliveWriter) Write(data []byte) (int, error) {
	w.suspend()
	if w.ResponseWriter == nil {
		return 0, nil
	}
	n, err := w.ResponseWriter.Write(data)
	w.markLateError(data)
	return n, err
}

func (w *claudeMessagesJSONKeepaliveWriter) WriteString(s string) (int, error) {
	w.suspend()
	if w.ResponseWriter == nil {
		return 0, nil
	}
	n, err := w.ResponseWriter.WriteString(s)
	w.markLateError([]byte(s))
	return n, err
}

func (w *claudeMessagesJSONKeepaliveWriter) WriteHeader(code int) {
	w.suspend()
	if w.ResponseWriter != nil {
		w.k.mu.Lock()
		w.k.intendedStatus = code
		started := w.k.started
		w.k.mu.Unlock()
		if !started {
			w.ResponseWriter.WriteHeader(code)
		}
	}
}

func (w *claudeMessagesJSONKeepaliveWriter) WriteHeaderNow() {
	w.suspend()
	if w.ResponseWriter != nil {
		w.k.mu.Lock()
		w.k.businessCommitted = true
		w.k.mu.Unlock()
		w.ResponseWriter.WriteHeaderNow()
	}
}

func (w *claudeMessagesJSONKeepaliveWriter) Flush() {
	w.suspend()
	if w.ResponseWriter != nil {
		w.k.mu.Lock()
		w.k.businessCommitted = true
		w.k.mu.Unlock()
		w.ResponseWriter.Flush()
	}
}

func (w *claudeMessagesJSONKeepaliveWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if w.ResponseWriter == nil {
		return nil, nil, errors.New("response writer released")
	}
	return w.ResponseWriter.Hijack()
}

func (w *claudeMessagesJSONKeepaliveWriter) CloseNotify() <-chan bool {
	if w.ResponseWriter == nil {
		ch := make(chan bool)
		close(ch)
		return ch
	}
	return w.ResponseWriter.CloseNotify()
}

func (w *claudeMessagesJSONKeepaliveWriter) Pusher() http.Pusher {
	if w.ResponseWriter == nil {
		return nil
	}
	return w.ResponseWriter.Pusher()
}

func (w *claudeMessagesJSONKeepaliveWriter) Status() int {
	if w.k == nil || w.ResponseWriter == nil {
		return 0
	}
	w.k.mu.Lock()
	defer w.k.mu.Unlock()
	return w.ResponseWriter.Status()
}

func (w *claudeMessagesJSONKeepaliveWriter) Size() int {
	if w.k == nil || w.ResponseWriter == nil {
		return 0
	}
	w.k.mu.Lock()
	defer w.k.mu.Unlock()
	size := w.ResponseWriter.Size()
	if size < 0 {
		return size
	}
	real := size - w.k.bytes
	if real == 0 && !w.k.businessCommitted {
		return -1
	}
	return real
}

func (w *claudeMessagesJSONKeepaliveWriter) Written() bool {
	if w.k == nil || w.ResponseWriter == nil {
		return false
	}
	w.k.mu.Lock()
	defer w.k.mu.Unlock()
	return w.k.businessCommitted || w.ResponseWriter.Size() > w.k.bytes
}

// markLateError runs on the request goroutine after the heartbeat has stopped.
func (w *claudeMessagesJSONKeepaliveWriter) markLateError(body []byte) {
	if w.k == nil {
		return
	}
	w.k.mu.Lock()
	started, status := w.k.started, w.k.intendedStatus
	w.k.mu.Unlock()
	if !started || status < 400 {
		return
	}
	errType := gjson.GetBytes(body, "error.type").String()
	if errType == "" {
		errType = "api_error"
	}
	message := gjson.GetBytes(body, "error.message").String()
	if message == "" {
		message = http.StatusText(status)
	}
	MarkOpsStreamErrorValue(w.k.context, OpsStreamError{
		ErrType: errType, Code: gjson.GetBytes(body, "error.code").String(),
		Message: message, IntendedStatus: status, CountTowardsSLA: true, NonStream: true,
	})
}
