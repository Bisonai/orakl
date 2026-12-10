package proxyenv

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func setEnv(t *testing.T, proxies, fetcherProxies, wsProxy string) {
	t.Helper()
	t.Setenv(EnvProxies, proxies)
	t.Setenv(EnvLegacyFetcherProxies, fetcherProxies)
	t.Setenv(EnvLegacyWebsocketProxy, wsProxy)
}

func TestNothingSet(t *testing.T) {
	setEnv(t, "", "", "")
	assert.False(t, Unified())
	h, err := HTTP()
	assert.NoError(t, err)
	assert.Empty(t, h)
	w, err := Websocket()
	assert.NoError(t, err)
	assert.Empty(t, w)
}

// PROXIES wins over the legacy variables and feeds both HTTP and websockets;
// ws:// is an alias of http://.
func TestUnified(t *testing.T) {
	setEnv(t, " http://172.0.200.20:4000/ , ws://172.0.200.42:4000,", "kr=http://3.39.22.82:80", "ws://10.0.0.9:1")
	assert.True(t, Unified())

	h, err := HTTP()
	assert.NoError(t, err)
	if assert.Len(t, h, 2) {
		assert.Equal(t, "http://172.0.200.20:4000", h[0].URL())
		assert.Equal(t, "http://172.0.200.42:4000", h[1].URL())
		assert.Nil(t, h[0].Location)
		assert.Nil(t, h[1].Location)
	}

	w, err := Websocket()
	assert.NoError(t, err)
	assert.Equal(t, []string{"http://172.0.200.20:4000", "http://172.0.200.42:4000"}, w)
}

func TestUnifiedRejects(t *testing.T) {
	for _, bad := range []string{
		"kr=http://3.39.22.82:80",   // no locations with PROXIES
		"https://172.0.200.20:4000", // proxy spoken to in plain HTTP only
		"socks5://172.0.200.20:1080",
		"172.0.200.20:4000",
		"http://host",
		"http://host:0",
		"http://host:4000/path",
		"http://user:pw@host:4000",
	} {
		setEnv(t, bad, "", "")
		_, err := HTTP()
		assert.Error(t, err, bad)
		_, err = Websocket()
		assert.Error(t, err, bad)
	}
}

// Without PROXIES: FETCHER_PROXIES (with locations) and WS_PROXY, unchanged.
func TestLegacy(t *testing.T) {
	setEnv(t, "", " http://172.0.200.20:4000/ , kr=http://3.39.22.82:80,", "ws://172.0.200.20:4000")
	assert.False(t, Unified())

	h, err := HTTP()
	assert.NoError(t, err)
	if assert.Len(t, h, 2) {
		assert.Equal(t, "http://172.0.200.20:4000", h[0].URL())
		assert.Nil(t, h[0].Location)
		assert.Equal(t, "http://3.39.22.82:80", h[1].URL())
		if assert.NotNil(t, h[1].Location) {
			assert.Equal(t, "kr", *h[1].Location)
		}
	}

	w, err := Websocket()
	assert.NoError(t, err)
	assert.Equal(t, []string{"ws://172.0.200.20:4000"}, w)

	setEnv(t, "", "http://[2001:db8::1]:4000", "")
	h, err = HTTP()
	assert.NoError(t, err)
	if assert.Len(t, h, 1) {
		assert.Equal(t, "http://[2001:db8::1]:4000", h[0].URL())
	}
	w, err = Websocket()
	assert.NoError(t, err)
	assert.Empty(t, w)

	for _, bad := range []string{"kr=", "=http://host:4000", "http://host:99999"} {
		setEnv(t, "", bad, "")
		_, err = HTTP()
		assert.Error(t, err, bad)
	}
}
