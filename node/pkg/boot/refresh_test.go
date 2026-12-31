package boot

import (
	"context"
	"io"
	"net"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/boot/utils/peerstore"
	libp2pSetup "bisonai.com/orakl/node/pkg/libp2p/setup"
	libp2pUtils "bisonai.com/orakl/node/pkg/libp2p/utils"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/p2p/protocol/ping"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newHost(t *testing.T) host.Host {
	t.Helper()
	h, err := libp2pSetup.NewHost(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func newStore(t *testing.T) *peerstore.Store {
	t.Helper()
	s, err := peerstore.Open(context.Background(), filepath.Join(t.TempDir(), "boot.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func addPeer(t *testing.T, s *peerstore.Store, url string) {
	t.Helper()
	_, _, err := s.Insert(context.Background(), url)
	require.NoError(t, err)
}

func hostURL(t *testing.T, h host.Host) string {
	t.Helper()
	url, err := libp2pUtils.ExtractConnectionUrl(h)
	require.NoError(t, err)
	return url
}

// refresh runs one refresh and returns how many peers are left.
func refresh(t *testing.T, r *Refresher, s *peerstore.Store) int {
	t.Helper()
	require.NoError(t, r.RefreshJob(context.Background()))
	peers, err := s.List(context.Background())
	require.NoError(t, err)
	return len(peers)
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

func listenerURL(ln net.Listener, h host.Host) string {
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return "/ip4/127.0.0.1/tcp/" + port + "/p2p/" + h.ID().String()
}

// addUnresponsivePeers stores n peers that accept TCP connections but never answer.
func addUnresponsivePeers(t *testing.T, s *peerstore.Store, n int) {
	t.Helper()
	for range n {
		ln := listen(t)
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				t.Cleanup(func() { _ = c.Close() })
			}
		}()
		addPeer(t, s, listenerURL(ln, newHost(t)))
	}
}

// No t.Parallel in this file: the SQLite driver has data races between stores
// of one process.
func TestRefreshEvictsClosedPeerWithoutWaiting(t *testing.T) {
	// one thread: the refresh usually runs before the close is noticed
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))

	for i := range 6 {
		// new boot host: libp2p rate limits connections per IP
		boot, h, s := newHost(t), newHost(t), newStore(t)
		addPeer(t, s, hostURL(t, h))
		r := NewRefresher(boot, s)
		require.Equal(t, 1, refresh(t, r, s), "live peer, round %d", i)
		require.NoError(t, h.Close())
		require.Zero(t, refresh(t, r, s), "closed peer kept, round %d", i)
	}
}

// The peer dies without its connection closing (no FIN): a proxy in between
// keeps the connection to the boot host open.
func TestRefreshEvictsDeadPeerOnOpenConnection(t *testing.T) {
	boot, h, s := newHost(t), newHost(t), newStore(t)

	var cut atomic.Bool // drop what h sends, also its goodbye
	ln := listen(t)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		t.Cleanup(func() { _ = c.Close() })
		target := strings.Split(hostURL(t, h), "/")
		up, err := net.Dial("tcp4", net.JoinHostPort(target[2], target[4]))
		if err != nil {
			return
		}
		go func() { _, _ = io.Copy(up, c); _, _ = io.Copy(io.Discard, c) }()
		buf := make([]byte, 32*1024)
		for {
			n, err := up.Read(buf)
			if err != nil {
				return
			}
			if !cut.Load() {
				_, _ = c.Write(buf[:n])
			}
		}
	}()
	addPeer(t, s, listenerURL(ln, h))

	r := NewRefresher(boot, s)
	require.Equal(t, 1, refresh(t, r, s))
	require.NoError(t, ln.Close())
	cut.Store(true)
	require.NoError(t, h.Close())

	for i := 1; i < maxSilentRefreshes; i++ {
		require.Equal(t, network.Connected, boot.Network().Connectedness(h.ID()))
		require.Equal(t, 1, refresh(t, r, s), "evicted after %d lost pings", i)
	}
	require.Zero(t, refresh(t, r, s), "dead peer kept")
}

func TestRefreshKeepsPeerWithoutPing(t *testing.T) {
	for name, removedLater := range map[string]bool{"never had it": false, "removed later": true} {
		t.Run(name, func(t *testing.T) {
			boot, h, s := newHost(t), newHost(t), newStore(t)
			addPeer(t, s, hostURL(t, h))
			r := NewRefresher(boot, s)

			if !removedLater {
				h.RemoveStreamHandler(ping.ID)
			}
			require.Equal(t, 1, refresh(t, r, s))
			h.RemoveStreamHandler(ping.ID)

			conn := boot.Network().ConnsToPeer(h.ID())[0]
			for range maxSilentRefreshes + 1 {
				require.Equal(t, 1, refresh(t, r, s))
				require.Empty(t, r.silent)
			}
			// removed later: the first ping can end in a stream reset, answered
			// by one new dial
			if !removedLater {
				assert.False(t, conn.IsClosed(), "connection to a healthy peer closed")
			}
		})
	}
}

func TestRefreshKeepsPeerAfterLostPing(t *testing.T) {
	boot, h, s := newHost(t), newHost(t), newStore(t)
	addPeer(t, s, hostURL(t, h))

	var lose atomic.Bool
	pings := ping.NewPingService(h)
	h.SetStreamHandler(ping.ID, func(st network.Stream) {
		if lose.Load() {
			_, _ = io.Copy(io.Discard, st) // read, never answer
			return
		}
		pings.PingHandler(st)
	})

	r := NewRefresher(boot, s)
	require.Equal(t, 1, refresh(t, r, s))
	conn := boot.Network().ConnsToPeer(h.ID())[0]

	lose.Store(true)
	require.Equal(t, 1, refresh(t, r, s))
	require.Len(t, r.silent, 1)
	lose.Store(false)
	require.Equal(t, 1, refresh(t, r, s))
	require.Empty(t, r.silent, "an answer must reset the count")
	assert.False(t, conn.IsClosed(), "one lost ping closed the connection")

	// never answers, but can still be dialed: stays however often it is checked
	lose.Store(true)
	for range maxSilentRefreshes {
		require.Equal(t, 1, refresh(t, r, s))
	}
	assert.True(t, conn.IsClosed(), "silent peer must be dialed again")
}

func TestRefreshKeepsPeerResettingPings(t *testing.T) {
	boot, h, s := newHost(t), newHost(t), newStore(t)
	addPeer(t, s, hostURL(t, h))
	h.SetStreamHandler(ping.ID, func(st network.Stream) { _ = st.Reset() })

	r := NewRefresher(boot, s)
	for range maxSilentRefreshes + 1 {
		require.Equal(t, 1, refresh(t, r, s))
	}
}

func TestRefreshWithDeadPeersFitsInterval(t *testing.T) {
	boot, h, s := newHost(t), newHost(t), newStore(t)
	addUnresponsivePeers(t, s, 5)
	addPeer(t, s, hostURL(t, h))

	start := time.Now()
	require.Equal(t, 1, refresh(t, NewRefresher(boot, s), s), "only the live peer stays")
	assert.Less(t, time.Since(start), REFRESH_INTERVAL)
}

func TestRefreshCutByShutdownEvictsNobody(t *testing.T) {
	boot, s := newHost(t), newStore(t)
	addUnresponsivePeers(t, s, 2)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	require.Error(t, NewRefresher(boot, s).RefreshJob(ctx))
	peers, err := s.List(context.Background())
	require.NoError(t, err)
	assert.Len(t, peers, 2)
}

// A peer that comes back and syncs while the refresh still checks another one
// must stay listed.
func TestRefreshKeepsPeerSyncingDuringRefresh(t *testing.T) {
	ctx := context.Background()
	boot, dead, s := newHost(t), newHost(t), newStore(t)
	url := hostURL(t, dead)
	addPeer(t, s, url)
	require.NoError(t, dead.Close())
	addUnresponsivePeers(t, s, 1) // keeps the refresh running for seconds

	done := make(chan error, 1)
	go func() { done <- NewRefresher(boot, s).RefreshJob(ctx) }()

	// the refused dial is judged well within this time
	time.Sleep(3 * time.Second)
	require.Empty(t, done, "refresh ended too early to test anything")
	_, err := s.Register(ctx, url)
	require.NoError(t, err)

	require.NoError(t, <-done)
	peers, err := s.List(ctx)
	require.NoError(t, err)
	require.Len(t, peers, 1)
	assert.Equal(t, url, peers[0].Url)
}

// Same, but the sync comes during the peer's own failing check.
func TestRefreshKeepsPeerSyncingDuringItsCheck(t *testing.T) {
	ctx := context.Background()
	boot, s := newHost(t), newStore(t)
	addUnresponsivePeers(t, s, 1)
	before, err := s.List(ctx)
	require.NoError(t, err)

	r := NewRefresher(boot, s)
	done := make(chan error, 1)
	go func() { done <- r.RefreshJob(ctx) }()
	time.Sleep(time.Second)
	require.Empty(t, done, "check ended too early to test anything")
	_, err = s.Register(ctx, before[0].Url)
	require.NoError(t, err)
	require.NoError(t, <-done)

	after, err := s.List(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, after)

	require.Zero(t, refresh(t, r, s), "still dead at the next refresh")
}
