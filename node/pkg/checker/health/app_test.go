//nolint:all
package health

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/testutil/testenv"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
)

// redisURL returns a redis:// URL for REDIS_HOST/REDIS_PORT, falling back to
// the in-process miniredis server when REDIS_HOST is unset.
func redisURL(t *testing.T) string {
	t.Helper()
	testenv.Redis(t)
	return "redis://" + net.JoinHostPort(os.Getenv("REDIS_HOST"), os.Getenv("REDIS_PORT"))
}

func TestSelectHealthCheckJSON(t *testing.T) {
	// mainnet picks the cypress bundle; kairos picks the baobab bundle
	// (the embedded JSON filenames stay literal).
	raw, ok := selectHealthCheckJSON("mainnet")
	assert.True(t, ok, "mainnet should select a bundle")
	assert.True(t, bytes.Equal(raw, cypressJSON), "mainnet should pick cypress_healthcheck.json")

	raw, ok = selectHealthCheckJSON("kairos")
	assert.True(t, ok, "kairos should select a bundle")
	assert.True(t, bytes.Equal(raw, baobabJSON), "kairos should pick baobab_healthcheck.json")

	_, ok = selectHealthCheckJSON("invalid")
	assert.False(t, ok, "unknown chain should not select a bundle")
}

func TestBundledTargets(t *testing.T) {
	// a target that is no longer deployed raises a permanent alert
	for chain, want := range map[string][]string{
		"mainnet": {"orakl-boot-api", "orakl-dal", "orakl-node", "redis-node-master"},
		"kairos":  {"orakl-boot-api", "orakl-dal", "orakl-delegator", "orakl-node", "redis-node-master"},
	} {
		raw, ok := selectHealthCheckJSON(chain)
		assert.True(t, ok)
		var targets []HealthCheckUrl
		assert.NoError(t, json.Unmarshal(raw, &targets))
		names := []string{}
		for _, target := range targets {
			names = append(names, target.Name)
		}
		assert.ElementsMatch(t, want, names, chain)
	}
}

func TestCheckUrl(t *testing.T) {
	ctx := context.Background()
	// Test case 1: URL with "http" prefix
	httpUrl := HealthCheckUrl{Url: "http://example.com"}
	if !checkUrl(ctx, httpUrl) {
		t.Errorf("checkUrl(%s) = false, expected true", httpUrl.Url)
	}

	// Test case 2: URL with "redis" prefix
	redisUrl := HealthCheckUrl{Url: redisURL(t)}
	if !checkUrl(ctx, redisUrl) {
		t.Errorf("checkUrl(%s) = false, expected true", redisUrl.Url)
	}

	// Test case 3: Invalid URL
	invalidUrl := HealthCheckUrl{Url: "invalid-url"}
	if checkUrl(ctx, invalidUrl) {
		t.Errorf("checkUrl(%s) = true, expected false", invalidUrl.Url)
	}
}

func TestCheckHttp(t *testing.T) {
	// Test case 1: Valid URL with HTTP 200 response
	validUrl := "http://example.com"
	if !checkHttp(context.Background(), validUrl) {
		t.Errorf("checkHttp(%s) = false, expected true", validUrl)
	}

	// Test case 2: Valid URL with non-200 response
	non200Url := "http://example.com/nonexistent"
	if checkHttp(context.Background(), non200Url) {
		t.Errorf("checkHttp(%s) = true, expected false", non200Url)
	}

	// Test case 3: Invalid URL
	invalidUrl := "invalid-url"
	if checkHttp(context.Background(), invalidUrl) {
		t.Errorf("checkHttp(%s) = true, expected false", invalidUrl)
	}
}

func TestCheckRedis(t *testing.T) {
	ctx := context.Background()
	url := redisURL(t)

	result := checkRedis(ctx, url)

	assert.True(t, result)
}

func TestRedactURL(t *testing.T) {
	cases := map[string]string{
		"postgresql://user:secret@10.0.0.1:5432/node": "postgresql://user:xxxxx@10.0.0.1:5432/node",
		"http://orakl-api.orakl.svc/health":           "http://orakl-api.orakl.svc/health",
		"postgresql://user:p%zz@host/db":              "<unparsable url>",
	}
	for in, want := range cases {
		if got := redactURL(in); got != want {
			t.Errorf("redactURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// silentListener accepts TCP connections and never answers.
func silentListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		var conns []net.Conn
		defer func() {
			for _, c := range conns {
				c.Close()
			}
		}()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns = append(conns, c)
		}
	}()
	return ln.Addr().String()
}

func withCheckTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := checkTimeout
	checkTimeout = d
	t.Cleanup(func() { checkTimeout = prev })
}

func assertTimesOut(t *testing.T, target HealthCheckUrl) {
	t.Helper()
	done := make(chan bool, 1)
	go func() { done <- checkUrl(context.Background(), target) }()
	select {
	case alive := <-done:
		assert.False(t, alive, "hung target must be reported down")
	case <-time.After(5 * time.Second):
		t.Fatalf("check of %s did not time out", target.Name)
	}
}

func TestCheckUrlHungHttpTimesOut(t *testing.T) {
	withCheckTimeout(t, 200*time.Millisecond)
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	assertTimesOut(t, HealthCheckUrl{Name: "http", Url: srv.URL})
}

func TestCheckUrlHungPostgresTimesOut(t *testing.T) {
	withCheckTimeout(t, 200*time.Millisecond)
	assertTimesOut(t, HealthCheckUrl{Name: "pg", Url: "postgresql://u:p@" + silentListener(t) + "/db?sslmode=disable&connect_timeout=0"})
}

func TestCheckUrlHungRedisTimesOut(t *testing.T) {
	withCheckTimeout(t, 200*time.Millisecond)
	assertTimesOut(t, HealthCheckUrl{Name: "redis", Url: "redis://" + silentListener(t)})
}

// useTargets makes Start check the given targets every interval.
func useTargets(t *testing.T, interval string, targets []HealthCheckUrl) {
	t.Helper()
	raw, err := json.Marshal(targets)
	assert.NoError(t, err)
	prev := baobabJSON
	baobabJSON = raw
	t.Cleanup(func() { baobabJSON = prev })
	t.Setenv("CHAIN", "kairos")
	t.Setenv("SERVICE_DB_URL", "")
	t.Setenv("HEALTH_CHECK_INTERVAL", interval)
	upGauge.Reset()
	lastCheckGauge.Set(0)
}

// startHealth runs Start in the background.
func startHealth(t *testing.T) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Start(ctx) }()
	return cancel, done
}

func requireReturns(t *testing.T, cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return after cancel")
	}
}

func TestHungTargetsAreCheckedInParallel(t *testing.T) {
	const timeout = time.Second
	withCheckTimeout(t, timeout)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(srv.Close)
	useTargets(t, "10ms", []HealthCheckUrl{
		{Name: "hung-1", Url: "redis://" + silentListener(t)},
		{Name: "hung-2", Url: "http://" + silentListener(t)},
		{Name: "healthy", Url: srv.URL},
	})
	startedAt := time.Now()
	cancel, done := startHealth(t)
	defer requireReturns(t, cancel, done)

	// the healthy target is updated while the hung ones are still pending
	assert.Eventually(t, func() bool { return testutil.CollectAndCount(upGauge) > 0 }, timeout*3/4, 5*time.Millisecond)
	assert.Equal(t, 1, testutil.CollectAndCount(upGauge))
	assert.Equal(t, 1.0, testutil.ToFloat64(upGauge.WithLabelValues("healthy")))
	assert.Zero(t, testutil.ToFloat64(lastCheckGauge), "round recorded before all targets were checked")

	assert.Eventually(t, func() bool { return testutil.ToFloat64(lastCheckGauge) > 0 }, 5*time.Second, 5*time.Millisecond)
	assert.Less(t, time.Since(startedAt), timeout*19/10, "round takes about one timeout")
	assert.Equal(t, 3, testutil.CollectAndCount(upGauge))
	assert.Zero(t, testutil.ToFloat64(upGauge.WithLabelValues("hung-1")))
	assert.Zero(t, testutil.ToFloat64(upGauge.WithLabelValues("hung-2")))
}

func TestStartReturnsOnCancel(t *testing.T) {
	t.Run("between rounds", func(t *testing.T) {
		useTargets(t, "1h", nil)
		cancel, done := startHealth(t)
		requireReturns(t, cancel, done)
	})
	t.Run("during a round", func(t *testing.T) {
		withCheckTimeout(t, time.Minute)
		started := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started <- struct{}{}
			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)
		useTargets(t, "10ms", []HealthCheckUrl{{Name: "hung", Url: srv.URL}})
		cancel, done := startHealth(t)
		<-started
		requireReturns(t, cancel, done)
		assert.Zero(t, testutil.CollectAndCount(upGauge), "interrupted check must not report the target down")
		assert.Zero(t, testutil.ToFloat64(lastCheckGauge), "interrupted round must not be recorded")
	})
}
