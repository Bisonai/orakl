package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/utils/configfetch/configfetchtest"
	"github.com/stretchr/testify/require"
)

// childEnv makes the test binary run main() instead of the tests. Its value
// selects how the feeds bundle is served (the DAL checker reads it on start).
const childEnv = "SENTINEL_TEST_CHILD"

func TestMain(m *testing.M) {
	mode := os.Getenv(childEnv)
	if mode == "" {
		os.Exit(m.Run())
	}
	if _, err := configfetchtest.Install(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "panic":
			panic("bundle handler")
		case "error":
			w.WriteHeader(http.StatusNotFound)
		default:
			_, _ = w.Write([]byte(`[{"name":"BTC-USDT"}]`))
		}
	})); err != nil {
		panic(err)
	}
	main()
}

type child struct {
	cmd    *exec.Cmd
	url    string
	exited chan struct{}
	output bytes.Buffer // read only after exited
}

// startSentinel runs main() in a child process whose checkers reach nothing.
func startSentinel(t *testing.T, mode string, extraEnv ...string) *child {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())

	c := &child{cmd: exec.Command(os.Args[0]), url: fmt.Sprintf("http://127.0.0.1:%d", port), exited: make(chan struct{})}
	const dead = "http://127.0.0.1:1"
	c.cmd.Env = append([]string{
		childEnv + "=" + mode,
		fmt.Sprintf("POR_PORT=%d", port),
		"CHAIN=mainnet",
		"JSON_RPC_URL=" + dead,
		"BALANCE_WALLETS=0x1000000000000000000000000000000000000001:1",
		"SUBMISSION_PROXY_CONTRACT=0x2000000000000000000000000000000000000000",
		"ORAKL_NODE_ADMIN_URL=" + dead,
		"DAL_API_KEY=key",
		"DAL_CHECK_REST_URL=" + dead,
		"DAL_CHECK_WS_URL=ws://127.0.0.1:1/v2/ws",
		"HEALTH_CHECK_INTERVAL=1h",
		"BALANCE_CHECK_INTERVAL=1h",
	}, extraEnv...)
	c.cmd.Stdout, c.cmd.Stderr = &c.output, &c.output
	require.NoError(t, c.cmd.Start())
	go func() {
		_ = c.cmd.Wait()
		close(c.exited)
	}()
	t.Cleanup(func() {
		_ = c.cmd.Process.Kill()
		<-c.exited
	})
	return c
}

// waitMetric waits until /metrics has a line with the prefix; the process
// must stay up meanwhile.
func (c *child) waitMetric(t *testing.T, prefix string) {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		if resp, err := http.Get(c.url + "/metrics"); err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if strings.Contains(string(body), "\n"+prefix) {
				return
			}
		}
		select {
		case <-c.exited:
			t.Fatalf("sentinel exited: %v", c.cmd.ProcessState)
		case <-deadline:
			t.Fatalf("no metric %s", prefix)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (c *child) requireRunning(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case <-c.exited:
		t.Fatalf("sentinel exited: %v", c.cmd.ProcessState)
	case <-time.After(d):
	}
}

func TestCheckerFailureKeepsSentinelRunning(t *testing.T) {
	for _, reason := range []string{"panic", "error"} {
		t.Run(reason, func(t *testing.T) {
			c := startSentinel(t, reason)
			c.waitMetric(t, `orakl_sentinel_checker_failures_total{checker="dal",reason="`+reason+`"} 1`)
			c.requireRunning(t, 200*time.Millisecond)
		})
	}
}

func TestSighupKeepsSentinelRunning(t *testing.T) {
	c := startSentinel(t, "ok")
	c.waitMetric(t, "orakl_balance_minimum_kaia")
	require.NoError(t, c.cmd.Process.Signal(syscall.SIGHUP))
	c.requireRunning(t, 500*time.Millisecond)
}

func TestConfigErrorIsFatal(t *testing.T) {
	for name, env := range map[string][]string{
		"missing key":           {"DAL_API_KEY="},
		"unparsable RPC URL":    {"JSON_RPC_URL=http://[secret"},
		"RPC URL, no scheme":    {"JSON_RPC_URL=rpc.example/secret"},
		"RPC URL, bad scheme":   {"JSON_RPC_URL=htp://rpc.example/secret"},
		"bad wallets, RPC down": {"BALANCE_WALLETS=x", "JSON_RPC_URL=ws://127.0.0.1:1"},
	} {
		t.Run(name, func(t *testing.T) {
			c := startSentinel(t, "ok", env...)
			select {
			case <-c.exited:
				require.Equal(t, 1, c.cmd.ProcessState.ExitCode())
				require.NotContains(t, c.output.String(), "secret")
			case <-time.After(10 * time.Second):
				t.Fatalf("sentinel runs with %s", env)
			}
		})
	}
}

// Dialing a dead ws:// endpoint fails right away, unlike http://.
func TestUnreachableRPCIsRetried(t *testing.T) {
	c := startSentinel(t, "ok", "JSON_RPC_URL=ws://127.0.0.1:1", "RUN_ONCHAIN_CHECKER=true")
	c.waitMetric(t, `orakl_sentinel_checker_failures_total{checker="balance",reason="error"} 1`)
	c.waitMetric(t, `orakl_sentinel_checker_failures_total{checker="onchain",reason="error"} 1`)
	c.requireRunning(t, 200*time.Millisecond)
}

func TestInvalidIntervalUsesDefault(t *testing.T) {
	for _, v := range []string{"0s", "-1s", "x"} {
		t.Run(v, func(t *testing.T) {
			c := startSentinel(t, "ok", "BALANCE_CHECK_INTERVAL="+v, "HEALTH_CHECK_INTERVAL="+v, "PEER_CHECK_INTERVAL="+v, "DAL_CHECK_INTERVAL="+v)
			c.waitMetric(t, "orakl_balance_minimum_kaia")
			c.requireRunning(t, time.Second)
			for _, name := range []string{"balance", "health", "peers", "dal"} {
				c.waitMetric(t, `orakl_sentinel_checker_failures_total{checker="`+name+`",reason="panic"} 0`)
			}
		})
	}
}

func TestPriceDiffThreshold(t *testing.T) {
	for v, want := range map[string]string{"": "0.01", "-0.5": "0.01", "0.005": "0.005"} {
		t.Run(v, func(t *testing.T) {
			c := startSentinel(t, "ok", "RUN_PRICE_CHECKER=true", "PRICE_CHECK_PAIRS=BTC-USDT", "PRICE_DIFF_THRESHOLD="+v)
			c.waitMetric(t, "orakl_price_check_threshold_ratio ")
			c.waitMetric(t, "orakl_price_check_threshold_ratio "+want+"\n")
			require.NoError(t, c.cmd.Process.Kill())
			<-c.exited
			if v == "" {
				require.NotContains(t, c.output.String(), "price diff threshold", "unset is not an error")
			}
		})
	}
}
