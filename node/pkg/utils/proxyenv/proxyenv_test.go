package proxyenv

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func setEnv(t *testing.T, proxies string) {
	t.Helper()
	t.Setenv(EnvProxies, proxies)
	for _, env := range removedEnvs {
		t.Setenv(env, "")
	}
}

func TestNothingSet(t *testing.T) {
	setEnv(t, "")
	h, err := HTTP()
	assert.NoError(t, err)
	assert.Empty(t, h)
	w, err := Websocket()
	assert.NoError(t, err)
	assert.Empty(t, w)
}

// PROXIES feeds both HTTP and websockets; ws:// is an alias of http://.
func TestProxies(t *testing.T) {
	setEnv(t, " http://172.0.200.20:4000/ , ws://172.0.200.42:4000,")

	h, err := HTTP()
	assert.NoError(t, err)
	if assert.Len(t, h, 2) {
		assert.Equal(t, "http://172.0.200.20:4000", h[0].URL())
		assert.Equal(t, "http://172.0.200.42:4000", h[1].URL())
	}

	w, err := Websocket()
	assert.NoError(t, err)
	assert.Equal(t, []string{"http://172.0.200.20:4000", "http://172.0.200.42:4000"}, w)

	setEnv(t, "http://[2001:db8::1]:4000")
	h, err = HTTP()
	assert.NoError(t, err)
	if assert.Len(t, h, 1) {
		assert.Equal(t, "http://[2001:db8::1]:4000", h[0].URL())
	}
}

func TestProxiesRejects(t *testing.T) {
	for _, bad := range []string{
		"kr=http://3.39.22.82:80",   // no location prefixes
		"https://172.0.200.20:4000", // proxy spoken to in plain HTTP only
		"socks5://172.0.200.20:1080",
		"172.0.200.20:4000",
		"http://host",
		"http://host:0",
		"http://host:99999",
		"http://host:4000/path",
		"http://user:pw@host:4000",
	} {
		setEnv(t, bad)
		_, err := HTTP()
		assert.Error(t, err, bad)
		_, err = Websocket()
		assert.Error(t, err, bad)
	}
}

// The removed variables fail loudly instead of being ignored (= direct fetches).
func TestRemovedEnvsRejected(t *testing.T) {
	for _, env := range removedEnvs {
		setEnv(t, "http://172.0.200.20:4000")
		t.Setenv(env, "http://172.0.200.20:4000")
		_, err := HTTP()
		assert.ErrorContains(t, err, env)
		_, err = Websocket()
		assert.ErrorContains(t, err, env)
	}
}
