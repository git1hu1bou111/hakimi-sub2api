package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestContentModerationQueuedAuditDoesNotNeedIngressBody(t *testing.T) {
	requests := make(chan moderationAPIRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request moderationAPIRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode moderation request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests <- request
		_ = json.NewEncoder(w).Encode(moderationAPIResponse{
			Results: []moderationAPIResult{{CategoryScores: map[string]float64{"sexual": 0.9}}},
		})
	}))
	defer server.Close()
	cfg := defaultContentModerationConfig()
	cfg.Enabled = true
	cfg.Mode = ContentModerationModeObserve
	cfg.BaseURL = server.URL
	cfg.APIKeys = []string{"test-key"}
	repo := &contentModerationTestRepo{}
	svc := NewContentModerationService(nil, repo, nil, nil, nil, nil, nil, nil)
	body := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"audit this text"},{"type":"image","source":{"type":"url","url":"https://images.example/a.png"}}]}]}`)
	content := ExtractContentModerationInput(ContentModerationProtocolAnthropicMessages, body)
	wantHash := content.Hash()
	input := ContentModerationCheckInput{UserID: 81, APIKeyID: 82, Protocol: ContentModerationProtocolAnthropicMessages, Body: body}
	svc.enqueueAsync(input, cfg, content, wantHash)
	task := <-svc.asyncQueueOf()
	require.Nil(t, task.input.Body)
	require.Equal(t, int64(81), task.input.UserID)
	require.Equal(t, int64(82), task.input.APIKeyID)
	require.Equal(t, wantHash, task.inputHash)
	clear(body)
	require.Equal(t, "audit this text", task.content.Text)
	require.Equal(t, []string{"https://images.example/a.png"}, task.content.Images)
	require.Equal(t, wantHash, task.content.Hash())
	queueDelay := 25
	decision := svc.checkSync(context.Background(), task.input, cfg, task.content, task.inputHash, &queueDelay, false)
	require.True(t, decision.Flagged)
	require.False(t, decision.Blocked, "observe mode must remain non-blocking")
	var request moderationAPIRequest
	select {
	case request = <-requests:
	case <-time.After(time.Second):
		t.Fatal("extracted audit content was not sent")
	}
	wantJSON, err := json.Marshal(content.ModerationInput())
	require.NoError(t, err)
	gotJSON, err := json.Marshal(request.Input)
	require.NoError(t, err)
	require.JSONEq(t, string(wantJSON), string(gotJSON))
	logs := requireContentModerationLogCount(t, repo, 1)
	require.Equal(t, int64(81), *logs[0].UserID)
	require.Equal(t, int64(82), *logs[0].APIKeyID)
	require.Equal(t, "audit this text", logs[0].InputExcerpt)
}

// Return only the retained owners. Their scalar IDs, queue metadata and log
// must not accidentally retain the allocation that held the full request.
func queuedModerationBodyForCollection(recordOnly bool) (*ContentModerationService, <-chan struct{}) {
	collected := make(chan struct{})
	buffer := new([1 << 20]byte)
	runtime.SetFinalizer(buffer, func(*[1 << 20]byte) { close(collected) })
	input := ContentModerationCheckInput{UserID: 81, APIKeyID: 82, Body: buffer[:]}
	cfg := defaultContentModerationConfig()
	svc := NewContentModerationService(nil, nil, nil, nil, nil, nil, nil, nil)
	if recordOnly {
		log := svc.buildLog(input, cfg, ContentModerationActionAllow, false, "", 0, nil, "audit excerpt", nil, nil, "")
		svc.enqueueRecord(input, cfg, log, "audit-hash", false, false)
	} else {
		svc.enqueueAsync(input, cfg, ContentModerationInput{Text: "audit excerpt"}, "audit-hash")
	}
	return svc, collected
}

func TestContentModerationQueuedTasksAllowIngressBodyCollection(t *testing.T) {
	for _, recordOnly := range []bool{false, true} {
		t.Run(map[bool]string{false: "audit", true: "record"}[recordOnly], func(t *testing.T) {
			svc, collected := queuedModerationBodyForCollection(recordOnly)
			require.Eventually(t, func() bool {
				runtime.GC()
				select {
				case <-collected:
					return true
				default:
					return false
				}
			}, 3*time.Second, 10*time.Millisecond, "queued audit/log metadata still retains the full ingress body")
			runtime.KeepAlive(svc)
			task := <-svc.asyncQueueOf()
			require.Nil(t, task.input.Body)
			require.Equal(t, "audit-hash", task.inputHash)
			if recordOnly {
				require.Equal(t, int64(81), *task.log.UserID)
				require.Equal(t, int64(82), *task.log.APIKeyID)
				require.Equal(t, "audit excerpt", task.log.InputExcerpt)
			} else {
				require.Equal(t, "audit excerpt", task.content.Text)
			}
		})
	}
}
