package checker

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestInterval(t *testing.T) {
	for raw, want := range map[string]time.Duration{"": time.Minute, "x": time.Minute, "0s": time.Minute, "-1s": time.Minute, "5s": 5 * time.Second} {
		t.Setenv("TEST_INTERVAL", raw)
		assert.Equal(t, want, Interval("TEST_INTERVAL", time.Minute), "%q", raw)
	}
}

func TestRPCURL(t *testing.T) {
	for _, raw := range []string{"", "http://[secret", "secret:8545", "rpc.example/secret", "htp://rpc.example/secret", "http://"} {
		t.Setenv("JSON_RPC_URL", raw)
		_, err := RPCURL()
		assert.ErrorIs(t, err, ErrConfig, "%q", raw)
		assert.NotContains(t, err.Error(), "secret")
	}
	for _, raw := range []string{"http://127.0.0.1:1", "https://rpc.example/key", "ws://127.0.0.1:1", "wss://rpc.example"} {
		t.Setenv("JSON_RPC_URL", raw)
		got, err := RPCURL()
		assert.NoError(t, err)
		assert.Equal(t, raw, got)
	}
}
