package handler

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/stretchr/testify/require"
)

func TestResponsesEarlyReleasePreservesLateCyberSessionKeys(t *testing.T) {
	body := []byte(`{"input":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}],"prompt_cache_key":"from-body"}`)
	c := newTestGinContext()
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	expected := buildCyberSessionBlock(123, c, body)
	require.NotEmpty(t, expected.Keys)
	require.NotEmpty(t, expected.TranscriptLengths)

	require.Equal(t, expected, retainedCyberSessionBlock(123, c, body))
	require.True(t, trySaveResponsesCyberBlock(c, 123, body))
	clear(body)
	require.Equal(t, expected, retainedCyberSessionBlock(123, c, nil))
	require.Empty(t, retainedCyberSessionBlock(124, c, nil).Keys)
}

func TestResponsesSnapshotFallsBackToOriginalWhenBusyOrOversize(t *testing.T) {
	c := newTestGinContext()
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	require.False(t, trySaveResponsesCyberBlock(c, 1, make([]byte, maxResponsesSnapshotInputBytes+1)))
	body := []byte(`{"input":"new turn","prompt_cache_key":"example"}`)
	for i := 0; i < cap(responsesSnapshotSlots); i++ {
		responsesSnapshotSlots <- struct{}{}
		defer func() { <-responsesSnapshotSlots }()
	}
	require.False(t, trySaveResponsesCyberBlock(c, 1, body))
	_, saved := c.Get(responsesCyberBlockSnapshotKey)
	require.False(t, saved)
	require.Equal(t, buildCyberSessionBlock(1, c, body), retainedCyberSessionBlock(1, c, body))
}

func TestFinishResponsesInputReleasesPrereadCopiesAndReservation(t *testing.T) {
	body := bytes.Repeat([]byte("a"), 750)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	budget := pkghttputil.NewBodyMemoryBudget(1024)
	ctx, release := pkghttputil.WithRequestBodyMemoryBudget(req.Context(), budget)
	defer release()
	req = req.WithContext(ctx)
	original, err := pkghttputil.ReadRequestBodyWithPrealloc(req)
	require.NoError(t, err)
	req.Body = pkghttputil.NewPrereadBody(original)
	req.GetBody = func() (io.ReadCloser, error) { return http.NoBody, nil }
	earlierRequest := req
	req = req.WithContext(req.Context())

	second := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
	ctx2, release2 := pkghttputil.WithRequestBodyMemoryBudget(second.Context(), budget)
	defer release2()
	second = second.WithContext(ctx2)
	_, err = pkghttputil.ReadRequestBodyWithPrealloc(second)
	require.ErrorIs(t, err, pkghttputil.ErrRequestBodyMemoryBudget)

	finishResponsesInput(req)
	require.Nil(t, req.GetBody)
	require.Equal(t, http.NoBody, req.Body)
	require.Empty(t, earlierRequest.Body.(*pkghttputil.PrereadBody).Bytes())

	got, err := pkghttputil.ReadRequestBodyWithPrealloc(second)
	require.NoError(t, err)
	require.Equal(t, body, got)
}
