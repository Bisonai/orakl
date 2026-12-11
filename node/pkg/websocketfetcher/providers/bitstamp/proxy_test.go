package bitstamp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The volume REST call goes through the fetcher's proxy (orakl proxies speak
// plain HTTP: the target arrives as an absolute http:// URL).
func TestFetchVolumesUsesProxy(t *testing.T) {
	var hits atomic.Int32
	var gotURL string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotURL = r.URL.String()
		_, _ = w.Write([]byte(`[{"timestamp":"1","volume":"12.5","pair":"BTC/USD"}]`))
	}))
	defer proxy.Close()

	cache := common.VolumeCacheMap{}
	err := FetchVolumes(context.Background(), proxy.URL, map[string][]int32{"BTCUSD": {7}}, &cache)
	require.NoError(t, err)

	assert.Equal(t, int32(1), hits.Load())
	assert.Equal(t, "http://www.bitstamp.net/api/v2/ticker/", gotURL)
	v, ok := cache.Get(7)
	require.True(t, ok)
	assert.Equal(t, 12.5, v.Volume)
}
