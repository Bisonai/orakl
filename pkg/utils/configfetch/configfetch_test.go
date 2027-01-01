package configfetch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const validBundle = `[{"name":"BTC-USDT","feeds":[]}]`

// fastPolicy shrinks the retry policy and clears the App env for one test.
func fastPolicy(t *testing.T) {
	t.Helper()
	origRounds, origBackoff, origTimeout := rounds, backoff, timeout
	rounds, backoff, timeout = 3, time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { rounds, backoff, timeout = origRounds, origBackoff, origTimeout })
	for _, k := range []string{"CONFIG_GITHUB_APP_CLIENT_ID", "CONFIG_GITHUB_INSTALLATION_ID", "CONFIG_GITHUB_APP_KEY", "CONFIG_GITHUB_REF"} {
		t.Setenv(k, "")
	}
}

// server configures the App against a fake GitHub API that mints tokens and
// answers contents requests with the given handlers in order (the last one
// repeats); it counts contents requests.
func server(t *testing.T, handlers ...http.HandlerFunc) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/access_tokens") {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"token":"tok","expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`))
			return
		}
		i := int(n.Add(1)) - 1
		if i >= len(handlers) {
			i = len(handlers) - 1
		}
		handlers[i](w, r)
	}))
	t.Cleanup(srv.Close)
	keyPEM, _ := writeKey(t, false)
	useGitHub(t, &fakeGitHub{srv: srv}, keyPEM)
	return &n
}

func status(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(code) }
}

func body(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(s)) }
}

func stall(w http.ResponseWriter, r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(time.Second):
	}
}

func TestURL(t *testing.T) {
	fastPolicy(t)
	assert.Equal(t, "https://api.github.com/repos/Bisonai/orakl-config/contents/mainnet_feeds.json?ref=master", URL(FeedsPath("mainnet")))
	assert.Equal(t, "https://api.github.com/repos/Bisonai/orakl-config/contents/kairos_feeds.json?ref=master", URL(FeedsPath("kairos")))
}

func TestAppNotConfigured(t *testing.T) {
	fastPolicy(t)
	_, err := Fetch(context.Background(), FeedsPath("mainnet"))
	require.ErrorContains(t, err, "GitHub App not configured")
}

func TestRetriesTransientThenSucceeds(t *testing.T) {
	fastPolicy(t)
	rounds = 4
	n := server(t, status(503), status(429), stall, body(validBundle))

	got, err := Get[[]map[string]any](context.Background(), FeedsPath("mainnet"))
	require.NoError(t, err)
	assert.Len(t, got, 1)
	assert.Equal(t, int32(4), n.Load())
}

func TestAllTransientFailsAfterRounds(t *testing.T) {
	fastPolicy(t)
	n := server(t, status(502))

	_, err := Fetch(context.Background(), FeedsPath("mainnet"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "round 3/3")
	assert.Equal(t, int32(3), n.Load())
}

func TestNotFoundIsNotRetried(t *testing.T) {
	fastPolicy(t)
	n := server(t, status(404))

	_, err := Fetch(context.Background(), FeedsPath("mainnet"))
	require.Error(t, err)
	assert.Equal(t, int32(1), n.Load())
}

func TestInvalidJSONIsNotRetried(t *testing.T) {
	fastPolicy(t)
	n := server(t, body("not json"))

	_, err := Fetch(context.Background(), FeedsPath("mainnet"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid JSON")
	assert.Equal(t, int32(1), n.Load())
}

func TestCtxCancelDuringBackoff(t *testing.T) {
	fastPolicy(t)
	backoff = time.Hour
	server(t, status(503))

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	_, err := Fetch(ctx, FeedsPath("mainnet"))
	assert.True(t, errors.Is(err, context.Canceled), "got %v", err)
}

func TestInvalidPath(t *testing.T) {
	fastPolicy(t)
	_, err := Fetch(context.Background(), "mainnet_feeds.json")
	assert.ErrorContains(t, err, "invalid config path")
}
