package ping

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"

	probing "github.com/prometheus-community/pro-bing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Production timings scaled down, so outages keep their real proportions.
const (
	scale          = 20
	scaledTimeout  = DefaultTimeout / scale
	scaledInterval = DefaultReconnectInterval / scale
	scaledOutage   = DefaultMinOutage / scale
)

var testEndpoints = []string{"8.8.8.8", "1.1.1.1", "208.67.222.222"}

// newScaledApp builds an App with scaled timings; mk makes the pinger of
// endpoint addr's attempt-th ping, from 0.
func newScaledApp(t *testing.T, mk func(addr string, attempt int) PingerInterface) *App {
	t.Helper()
	app, _ := newTestApp(t, testEndpoints, nil)
	app.timeout = scaledTimeout
	app.interval = scaledInterval
	app.minOutage = scaledOutage
	var mu sync.Mutex
	attempts := map[string]int{}
	app.newPinger = func(addr string, _ time.Duration) (PingerInterface, error) {
		mu.Lock()
		defer mu.Unlock()
		n := attempts[addr]
		attempts[addr]++
		return mk(addr, n), nil
	}
	return app
}

// requireKeepsRunning fails if the watchdog gives up within d.
func requireKeepsRunning(t *testing.T, app *App, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	begin := time.Now()
	app.Start(ctx)
	require.Error(t, ctx.Err(), "watchdog gave up after %s", time.Since(begin))
}

// Every ping is answered, each slower than the threshold: all endpoints are
// reachable, so the node must keep running.
func TestApp_Start_SlowRepliesKeepRunning(t *testing.T) {
	app := newScaledApp(t, func(_ string, attempt int) PingerInterface {
		return &fakePinger{rtt: 20 * time.Millisecond << attempt}
	})
	app.interval = testInterval
	app.minOutage = 0
	requireKeepsRunning(t, app, 200*time.Millisecond)
}

// About 10 s without replies, then they return.
func TestApp_Start_ShortBlipKeepsRunning(t *testing.T) {
	for name, lost := range map[string]fakePinger{
		"lost":        {silent: true},
		"unreachable": {err: errors.New("network is unreachable")}, // fails at once
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			app := newScaledApp(t, func(string, int) PingerInterface {
				if since := time.Since(start); since > 2*time.Second/scale && since < 12*time.Second/scale {
					p := lost
					return &p
				}
				return &fakePinger{rtt: time.Millisecond}
			})
			requireKeepsRunning(t, app, 20*time.Second/scale)
		})
	}
}

// An isolated node still gives up, about 35 s after losing its network.
func TestApp_Start_IsolationShutsDown(t *testing.T) {
	app := newScaledApp(t, func(string, int) PingerInterface { return &fakePinger{silent: true} })
	elapsed := startWithDeadline(t, app, context.Background(), 60*time.Second/scale)
	assert.GreaterOrEqual(t, elapsed, scaledOutage)
}

// A freeze longer than the outage bound loses only the pings in flight.
func TestApp_Start_FewFailsKeepRunning(t *testing.T) {
	app := newScaledApp(t, func(_ string, attempt int) PingerInterface {
		if attempt < DefaultMaxFails-1 {
			return &fakePinger{silent: true}
		}
		return &fakePinger{rtt: time.Millisecond}
	})
	app.minOutage = 0
	requireKeepsRunning(t, app, 40*time.Second/scale)
}

// The outage counts from the first miss since the last reply: a miss long ago
// must not let a few quick ones exit.
func TestApp_Start_OutageRestartsAfterReply(t *testing.T) {
	start := time.Now()
	var mu sync.Mutex
	late := map[string]int{} // misses after the recovery, per endpoint
	app := newScaledApp(t, func(addr string, attempt int) PingerInterface {
		miss := attempt == 0
		if time.Since(start) > testOutage+100*time.Millisecond {
			mu.Lock()
			defer mu.Unlock()
			if late[addr] < DefaultMaxFails {
				late[addr]++
				miss = true
			}
		}
		if miss {
			return &fakePinger{err: errors.New("network is unreachable")}
		}
		return &fakePinger{rtt: time.Millisecond}
	})
	app.interval = testInterval
	app.minOutage = testOutage
	requireKeepsRunning(t, app, 2*testOutage)
	for _, addr := range testEndpoints {
		assert.Equal(t, DefaultMaxFails, late[addr])
	}
}

// A duplicate endpoint must not keep the watchdog from giving up.
func TestApp_Start_DuplicateEndpointsShutDown(t *testing.T) {
	app, _ := newTestApp(t, []string{"8.8.8.8", "1.1.1.1", "8.8.8.8"}, func() *fakePinger {
		return &fakePinger{silent: true}
	})
	startWithDeadline(t, app, context.Background(), 3*time.Second)
}

func TestNew_NoEndpoints(t *testing.T) {
	app, err := New(WithEndpoints(nil))
	if err == nil {
		startWithDeadline(t, app, context.Background(), time.Second)
	}
	assert.Error(t, err)
}

const freezeEnv = "PING_TEST_FREEZE_SERVER"

// udpPinger pings over a real socket, so a frozen process finds its deadline
// passed and the reply queued when it resumes, as with ICMP.
type udpPinger struct {
	server, addr string
	stats        probing.Statistics
}

func (p *udpPinger) RunWithContext(ctx context.Context) error {
	conn, err := net.Dial("udp", p.server)
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	if err := conn.SetReadDeadline(deadline); err != nil {
		return err
	}
	begin := time.Now()
	if _, err := conn.Write([]byte(p.addr)); err != nil {
		return err
	}
	if _, err := conn.Read(make([]byte, 64)); err != nil {
		return err
	}
	p.stats.PacketsRecv, p.stats.AvgRtt = 1, time.Since(begin)
	return nil
}

func (p *udpPinger) Statistics() *probing.Statistics { return &p.stats }

// The whole process stops for 4 s (scaled) while pings are in flight, once or
// during two consecutive attempts; the network is fine throughout.
func TestApp_Start_ProcessFreezeKeepsRunning(t *testing.T) {
	if server := os.Getenv(freezeEnv); server != "" { // the process to freeze
		app := newScaledApp(t, func(addr string, _ int) PingerInterface {
			return &udpPinger{server: server, addr: addr}
		})
		requireKeepsRunning(t, app, 30*time.Second/scale)
		return
	}

	for name, freezes := range map[string]int{"once": 1, "twice in a row": 2} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server, err := net.ListenPacket("udp", "127.0.0.1:0")
			require.NoError(t, err)
			defer server.Close()

			cmd := exec.Command(os.Args[0], "-test.run=^TestApp_Start_ProcessFreezeKeepsRunning$")
			cmd.Env = append(os.Environ(), freezeEnv+"="+server.LocalAddr().String())

			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			require.NoError(t, cmd.Start())

			frozen := make(chan int, 1)
			go func() {
				count := 0
				defer func() { frozen <- count }()
				buf := make([]byte, 64)
				for round := 0; ; round++ {
					// one ping of every endpoint is in flight
					var from []net.Addr
					for range testEndpoints {
						_, addr, err := server.ReadFrom(buf)
						if err != nil {
							return
						}
						from = append(from, addr)
					}
					freeze := round >= 1 && round <= freezes
					if freeze {
						_ = cmd.Process.Signal(syscall.SIGSTOP)
						time.Sleep(10 * time.Millisecond) // until it stopped
						count++
					}
					for _, addr := range from {
						_, _ = server.WriteTo([]byte("reply"), addr)
					}
					if freeze {
						time.Sleep(4 * time.Second / scale)
						_ = cmd.Process.Signal(syscall.SIGCONT)
					}
				}
			}()

			err = cmd.Wait()
			server.Close()
			assert.NoError(t, err, "%s", &out)
			assert.Equal(t, freezes, <-frozen)
		})
	}
}
