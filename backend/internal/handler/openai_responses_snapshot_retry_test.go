package handler

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResponsesSnapshotRetriesAfterBusyWithoutChangingKeys(t *testing.T) {
	body := []byte(`{"instructions":"preserved context","input":[{"role":"user","content":"first"},{"role":"assistant","content":"reply"},{"role":"user","content":"second"}],"prompt_cache_key":"from-body"}`)
	c := newTestGinContext()
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Request.Header.Set("User-Agent", "snapshot-retry-test")
	expected := buildCyberSessionBlock(123, c, body)
	require.Len(t, expected.Keys, 3)
	require.Equal(t, []int{3, 2}, expected.TranscriptLengths)
	ownedSlots := 0
	for ownedSlots < cap(responsesSnapshotSlots) {
		responsesSnapshotSlots <- struct{}{}
		ownedSlots++
	}
	t.Cleanup(func() {
		for ownedSlots > 0 {
			<-responsesSnapshotSlots
			ownedSlots--
		}
	})
	require.False(t, trySaveResponsesCyberBlock(c, 123, body))
	_, saved := c.Get(responsesCyberBlockSnapshotKey)
	require.False(t, saved)
	require.Equal(t, expected, retainedCyberSessionBlock(123, c, body))
	<-responsesSnapshotSlots
	ownedSlots--
	require.True(t, trySaveResponsesCyberBlock(c, 123, body))
	clear(body)
	require.Equal(t, expected, retainedCyberSessionBlock(123, c, nil))
	require.Empty(t, retainedCyberSessionBlock(124, c, nil).Keys)
}
