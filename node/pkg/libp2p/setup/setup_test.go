package setup

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/libp2p/utils"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/net/swarm"
	"github.com/stretchr/testify/require"
)

func testHost(t *testing.T) (host.Host, string) {
	t.Helper()
	h, err := NewHost(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })
	url, err := utils.ExtractConnectionUrl(h)
	require.NoError(t, err)
	return h, url
}

// refusingPeer returns the URL of a host that is gone: its port refuses.
func refusingPeer(t *testing.T) string {
	t.Helper()
	h, url := testHost(t)
	require.NoError(t, h.Close())
	return url
}

// hangingPeer returns a peer URL whose port accepts but never answers, so a
// dial runs into its timeout.
func hangingPeer(t *testing.T) string {
	t.Helper()
	h, _ := testHost(t)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	_, port, err := net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)
	return "/ip4/127.0.0.1/tcp/" + port + "/p2p/" + h.ID().String()
}

func fakeBootAPI(t *testing.T, urls ...string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		peers := make([]BootPeerModel, len(urls))
		for i, url := range urls {
			peers[i] = BootPeerModel{ID: int64(i + 1), Url: url}
		}
		_ = json.NewEncoder(w).Encode(peers)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("BOOT_API_URL", srv.URL)
	t.Setenv("HOST_IP", "")
}

// Dead entries listed before a live peer don't delay its dial (#2773).
func TestSyncDeadPeersDoNotDelayLivePeer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h, self := testHost(t)
	live, liveURL := testHost(t)
	fakeBootAPI(t, refusingPeer(t), hangingPeer(t), self, liveURL)

	done := make(chan struct{})
	var known []peer.ID
	go func() {
		defer close(done)
		known, _ = SyncThroughBootApi(ctx, h)
	}()
	require.Eventually(t, func() bool { return h.Network().Connectedness(live.ID()) == network.Connected },
		4*time.Second, 5*time.Millisecond, "live peer waits for the dead ones")

	// the retries of the dead ones stop with ctx
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("sync did not stop on ctx cancel")
	}
	require.Len(t, known, 4, "every listed peer is known")
}

func TestSyncSingleDialAttempt(t *testing.T) {
	h, _ := testHost(t)
	fakeBootAPI(t, refusingPeer(t))
	start := time.Now()
	known, err := SyncThroughBootApi(context.Background(), h, WithSingleDialAttempt())
	require.NoError(t, err)
	require.Len(t, known, 1)
	require.Less(t, time.Since(start), 900*time.Millisecond, "no wait after a single attempt")
}

func TestSyncDialFilterHoldsForParallelDials(t *testing.T) {
	h, _ := testHost(t)
	yes, yesURL := testHost(t)
	no, noURL := testHost(t)
	fakeBootAPI(t, noURL, yesURL)
	known, err := SyncThroughBootApi(context.Background(), h, WithDialFilter(func(p peer.ID) bool { return p != no.ID() }))
	require.NoError(t, err)
	require.ElementsMatch(t, []peer.ID{yes.ID(), no.ID()}, known)
	require.Equal(t, network.Connected, h.Network().Connectedness(yes.ID()))
	require.Empty(t, h.Network().ConnsToPeer(no.ID()))
}

func TestOnlyDialBackoff(t *testing.T) {
	h, _ := testHost(t)
	info, err := utils.ConnectionUrl2AddrInfo(refusingPeer(t))
	require.NoError(t, err)

	err = h.Connect(context.Background(), *info)
	require.Error(t, err)
	require.False(t, onlyDialBackoff(err), "a real dial failed: %v", err)

	// within libp2p's 5 s dial backoff
	err = h.Connect(context.Background(), *info)
	require.ErrorIs(t, err, swarm.ErrDialBackoff)
	require.True(t, onlyDialBackoff(err), "nothing dialed: %v", err)

	// a new address of the same peer is dialed and refused, the old one is in backoff
	other, err := utils.ConnectionUrl2AddrInfo(refusingPeer(t))
	require.NoError(t, err)
	info.Addrs = other.Addrs
	err = h.Connect(context.Background(), *info)
	require.ErrorIs(t, err, swarm.ErrDialBackoff)
	require.False(t, onlyDialBackoff(err), "mixes backoff with a real failure: %v", err)

	require.False(t, onlyDialBackoff(context.Canceled))
}
