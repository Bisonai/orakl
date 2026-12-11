package request

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeProxy answers absolute-URI requests like an orakl proxy (plain HTTP)
// and counts the TCP connections opened to it.
func fakeProxy(t *testing.T, status int) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var conns atomic.Int64
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"price": 1}`))
	}))
	s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}
	s.Start()
	t.Cleanup(s.Close)
	return s, &conns
}

// Requests through one proxy reuse its connections, across target hosts and
// after non-200 responses, instead of opening one per request.
func TestProxyConnectionsAreReused(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusForbidden} {
		proxy, conns := fakeProxy(t, status)
		for i := 0; i < 20; i++ {
			host := []string{"a.test", "b.test"}[i%2]
			_, err := Request[map[string]any](WithEndpoint("https://"+host+"/x"), WithProxy(proxy.URL))
			if status == http.StatusOK {
				require.NoError(t, err)
			} else {
				var se *StatusError
				require.True(t, errors.As(err, &se))
				assert.Equal(t, status, se.Code)
				assert.True(t, errors.Is(err, errorSentinel.ErrRequestStatusNotOk))
			}
		}
		assert.Equal(t, int64(1), conns.Load(), "status %d", status)
	}
}

func TestProxyTransportShared(t *testing.T) {
	a, err := proxyTransport("http://10.0.0.1:4000")
	require.NoError(t, err)
	b, err := proxyTransport("http://10.0.0.1:4000")
	require.NoError(t, err)
	c, err := proxyTransport("http://10.0.0.2:4000")
	require.NoError(t, err)
	assert.Same(t, a, b)
	assert.NotSame(t, a, c)
	assert.Equal(t, proxyIdleConnTimeout, a.IdleConnTimeout)
}
