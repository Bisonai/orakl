package fetcher

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"

	"bisonai.com/orakl/node/pkg/utils/proxypool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func proxyOf(t *testing.T, s *httptest.Server) Proxy {
	t.Helper()
	u, err := url.Parse(s.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	return Proxy{Protocol: "http", Host: u.Hostname(), Port: port}
}

// A source that blocks the current proxy's IP (403) moves its host to the
// next proxy within the same request's retries; the host then stays there.
// A 404 (bad feed URL) does not move it.
func TestRequestFeedFailsOverOnBlock(t *testing.T) {
	var blockedHits atomic.Int64
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		blockedHits.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer blocked.Close()
	working := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"price": 1.5}`))
	}))
	defer working.Close()

	proxies := []Proxy{proxyOf(t, blocked), proxyOf(t, working)}
	urls := proxyURLs(proxies)
	host := ""
	for i := 0; ; i++ { // a host whose pool starts on the blocked proxy
		host = fmt.Sprintf("source-%d.test", i)
		if proxypool.Get("http/"+host, urls).Current() == urls[0] {
			break
		}
	}

	f := NewFetcher(Config{}, []Feed{}, &LatestFeedDataMap{FeedDataMap: make(map[int32]*FeedData)})
	feedURL := "http://" + host + "/price"
	result, err := f.requestFeed(&Definition{Url: &feedURL}, proxies)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"price": 1.5}, result)
	assert.Equal(t, int64(1), blockedHits.Load())

	_, err = f.requestFeed(&Definition{Url: &feedURL}, proxies)
	require.NoError(t, err)
	assert.Equal(t, int64(1), blockedHits.Load(), "host stays on the working proxy")

	missing := "http://" + host + "/missing"
	_, err = f.requestFeed(&Definition{Url: &missing}, proxies)
	assert.Error(t, err)
	assert.Equal(t, urls[1], proxypool.Get("http/"+host, urls).Current(), "404 keeps the proxy")
	assert.Equal(t, int64(1), blockedHits.Load())
}
