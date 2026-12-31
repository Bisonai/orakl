package helper

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/bus"
	"bisonai.com/orakl/node/pkg/libp2p/setup"
	"bisonai.com/orakl/node/pkg/libp2p/utils"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
)

// bootAPI serves list(n) as the peer list of the n-th sync.
func bootAPI(t *testing.T, list func(n int32) []host.Host) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		peers := []setup.BootPeerModel{}
		for _, h := range list(calls.Add(1)) {
			peers = append(peers, setup.BootPeerModel{Url: hostURLs[h.ID()]})
		}
		_ = json.NewEncoder(w).Encode(peers)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BOOT_API_URL", srv.URL)
	t.Setenv("HOST_IP", "")
}

// hostURLs keeps the URL of hosts, also after they closed. Set before use.
var hostURLs = map[peer.ID]string{}

func listedHost(t *testing.T) host.Host {
	t.Helper()
	h := newHost(t)
	url, err := utils.ExtractConnectionUrl(h)
	require.NoError(t, err)
	hostURLs[h.ID()] = url
	return h
}

// A peer restarts: its old ID is still listed, its new ID appears after the
// first sync. The dead old entry must not hold up the new one (#2773).
func TestRestartedPeerReconnectedWhileOldEntryListed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h, old, restarted := newHost(t), listedHost(t), listedHost(t)
	bootAPI(t, func(n int32) []host.Host {
		if n == 1 {
			return []host.Host{old}
		}
		return []host.Host{old, restarted}
	})
	app := New(bus.New(10), h)
	require.NoError(t, app.Run(ctx))
	require.NoError(t, dial(ctx, h, old)) // h dials first after a disconnect
	require.NoError(t, old.Close())

	require.Eventually(t, func() bool { return h.Network().Connectedness(restarted.ID()) == network.Connected },
		5*time.Second, 5*time.Millisecond, "new ID waits for the dead old one")
	require.Len(t, h.Network().ConnsToPeer(restarted.ID()), 1)
}

// A peer listed for the first time is dialing us right now, so it is dialed
// only by the next sync.
func TestNewlyListedPeerDialedByNextSync(t *testing.T) {
	h1, h2 := newHost(t), newHost(t)
	for _, pair := range [][2]host.Host{{h1, h2}, {h2, h1}} { // whichever ID is lower
		app := New(bus.New(10), pair[0])
		p := pair[1].ID()
		require.False(t, app.mayDial(p))
		app.prunePending([]peer.ID{p}, true)
		require.True(t, app.mayDial(p))
	}
}

func adminSync(t *testing.T, mb *bus.MessageBus) chan bus.MessageResponse {
	t.Helper()
	resp := make(chan bus.MessageResponse, 1)
	require.NoError(t, mb.Publish(bus.Message{From: bus.ADMIN, To: bus.LIBP2P, Content: bus.MessageContent{Command: bus.LIBP2P_SYNC}, Response: resp}))
	return resp
}

func waitResponse(t *testing.T, resp chan bus.MessageResponse) {
	t.Helper()
	select {
	case r := <-resp:
		require.True(t, r.Success)
	case <-time.After(5 * time.Second):
		t.Fatal("no response to admin sync")
	}
}

// An admin sync leaves a just lost peer to the side that dials first.
func TestAdminSyncKeepsOneSideDials(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h1, h2 := newHost(t), listedHost(t)
	bootAPI(t, func(int32) []host.Host { return []host.Host{h2} })
	mb := bus.New(10)
	app := New(mb, h1)
	app.yieldDelay = time.Hour
	require.NoError(t, app.Run(ctx))
	require.NoError(t, dial(ctx, h2, h1)) // h2 opened it: h2 dials first
	require.Eventually(t, func() bool { return h1.Network().Connectedness(h2.ID()) == network.Connected }, time.Second, time.Millisecond)
	require.NoError(t, h2.Network().ClosePeer(h1.ID()))
	require.Eventually(t, func() bool { return pendingLen(app) == 1 }, time.Second, time.Millisecond)

	waitResponse(t, adminSync(t, mb))
	require.Empty(t, h1.Network().ConnsToPeer(h2.ID()), "admin sync dialed a peer that dials us")
}

// Admin syncs and the worker share one sync at a time, minSyncInterval apart.
func TestAdminSyncSingleFlightWithWorker(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mb := bus.New(100)
	app := New(mb, newHost(t))
	other := newHost(t).ID()
	rec := &callRecorder{}
	var inFlight, maxInFlight atomic.Int32
	app.reconnect = func(context.Context, host.Host) ([]peer.ID, error) {
		rec.add()
		maxInFlight.Store(max(maxInFlight.Load(), inFlight.Add(1)))
		time.Sleep(50 * time.Millisecond)
		inFlight.Add(-1)
		return []peer.ID{other}, nil
	}
	app.minSyncInterval = 100 * time.Millisecond
	app.backoff = []time.Duration{time.Millisecond}
	require.NoError(t, app.Run(ctx))
	app.handleDisconnectEvent(evtNotConnected(other))
	for i := 0; i < 10; i++ {
		waitAll := []chan bus.MessageResponse{adminSync(t, mb), adminSync(t, mb), adminSync(t, mb)}
		for _, resp := range waitAll {
			waitResponse(t, resp)
		}
	}
	require.EqualValues(t, 1, maxInFlight.Load())
	times := rec.snapshot()
	for i := 1; i < len(times); i++ {
		require.GreaterOrEqual(t, times[i].Sub(times[i-1]), app.minSyncInterval, "gap %d", i)
	}
}

// A listed peer an admin sync didn't connect is retried by the worker.
func TestAdminSyncQueuesUnconnectedPeer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h1, h2 := newHost(t), listedHost(t)
	bootAPI(t, func(int32) []host.Host { return []host.Host{h2} })
	mb := bus.New(10)
	require.NoError(t, New(mb, h1).Run(ctx))
	waitResponse(t, adminSync(t, mb))
	require.Eventually(t, func() bool { return h1.Network().Connectedness(h2.ID()) == network.Connected },
		4*time.Second, 5*time.Millisecond)
}

// A peer that dialed us after the startup sync and dropped before Run is
// retried by this side too, after the other side had its turn (#2920).
func TestInboundPeerDroppedBeforeRunRetried(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h1, h2 := newHost(t), listedHost(t)
	bootAPI(t, func(int32) []host.Host { return []host.Host{h2} })
	app := New(bus.New(10), h1)
	app.yieldDelay = 500 * time.Millisecond
	require.NoError(t, dial(ctx, h2, h1))
	require.Eventually(t, func() bool { return h1.Network().Connectedness(h2.ID()) == network.Connected }, time.Second, time.Millisecond)
	require.NoError(t, h2.Network().ClosePeer(h1.ID()))
	require.Eventually(t, func() bool { return h1.Network().Connectedness(h2.ID()) == network.NotConnected }, time.Second, time.Millisecond)

	require.NoError(t, app.Run(ctx))
	require.False(t, app.mayDial(h2.ID()), "h2 opened the connection: it dials first")
	require.Eventually(t, func() bool { return h1.Network().Connectedness(h2.ID()) == network.Connected },
		4*time.Second, 5*time.Millisecond, "peer dropped before Run not retried")
}

// After a successful sync the worker looks again within maxSyncedWait, however
// long its backoff got: a listed peer that was unreachable for a while is
// reconnected soon after it recovers.
func TestListedPeerReconnectedSoonAfterRecovery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h1, h2 := newHost(t), newHost(t)
	rec := &callRecorder{}
	var reachable atomic.Bool
	app := New(bus.New(10), h1)
	app.reconnect = reachableFake(rec, &reachable, []peer.ID{h2.ID()}, h2)
	app.backoff = []time.Duration{time.Millisecond, time.Hour}
	app.maxSyncedWait = 100 * time.Millisecond
	app.minSyncInterval = 0
	app.SeedPending([]peer.ID{h2.ID()})
	require.NoError(t, app.Run(ctx))

	time.Sleep(500 * time.Millisecond) // well into the 1 h step
	require.LessOrEqual(t, len(rec.snapshot()), 7, "one sync per maxSyncedWait")
	require.NotEqual(t, network.Connected, h1.Network().Connectedness(h2.ID()))
	reachable.Store(true)
	require.Eventually(t, func() bool { return h1.Network().Connectedness(h2.ID()) == network.Connected },
		2*time.Second, 5*time.Millisecond, "recovered peer waits the long backoff")
}

// While the boot API fails, the worker keeps the full backoff.
func TestFailedSyncKeepsFullBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rec := &callRecorder{}
	app := New(bus.New(10), newHost(t))
	app.reconnect = func(context.Context, host.Host) ([]peer.ID, error) {
		rec.add()
		return nil, errors.New("boot api down")
	}
	app.backoff = []time.Duration{time.Hour}
	app.maxSyncedWait = time.Millisecond
	app.minSyncInterval = 0
	go app.reconnectWorker(ctx)

	app.handleDisconnectEvent(evtNotConnected(newHost(t).ID()))
	require.Eventually(t, func() bool { return len(rec.snapshot()) == 1 }, time.Second, time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	require.Len(t, rec.snapshot(), 1)
}
