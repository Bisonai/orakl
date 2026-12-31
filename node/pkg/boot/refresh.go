package boot

import (
	"context"
	"errors"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/boot/utils/peerstore"
	errorSentinel "bisonai.com/orakl/node/pkg/error"
	libp2pUtils "bisonai.com/orakl/node/pkg/libp2p/utils"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/protocol/ping"
	"github.com/multiformats/go-multistream"
	"github.com/rs/zerolog/log"
)

const (
	REFRESH_INTERVAL = 10 * time.Second
	// all peers are checked at once, so this also bounds one refresh; must
	// stay below REFRESH_INTERVAL
	checkTimeout = 8 * time.Second
	pingTimeout  = 2 * time.Second
	// refreshes in a row a connected peer may leave a ping unanswered before
	// its connection is closed and dialed again
	maxSilentRefreshes = 3
)

type peerState int

const (
	peerUnknown peerState = iota // not judged, kept
	peerAlive
	peerSilent // connected, ping unanswered, kept for now
	peerDead
)

// Refresher removes unreachable peers from the store. A peer is only removed
// after a failed dial, never for a failed ping alone. Not safe for concurrent
// RefreshJob calls.
type Refresher struct {
	host   host.Host
	store  *peerstore.Store
	silent map[int64]int // peer row id -> silent refreshes in a row
}

func NewRefresher(h host.Host, store *peerstore.Store) *Refresher {
	return &Refresher{host: h, store: store}
}

func (r *Refresher) RefreshJob(ctx context.Context) error {
	log.Info().Msg("Refreshing peers")
	mark := r.store.Mark()
	peers, err := r.store.List(ctx)
	if err != nil {
		return err
	}

	states := make([]peerState, len(peers))
	var wg sync.WaitGroup
	for i, p := range peers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			states[i] = r.check(ctx, p)
			// at once, not after the slowest check; a check cut by a shutdown
			// says nothing about the peer
			if states[i] == peerDead && ctx.Err() == nil {
				r.evict(ctx, p, mark)
			}
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}

	silent := map[int64]int{}
	for i, p := range peers {
		if states[i] == peerSilent {
			silent[p.ID] = r.silent[p.ID] + 1
			log.Warn().Str("peer", p.Url).Int("refreshes", silent[p.ID]).Msg("Connected peer does not answer ping")
		}
	}
	r.silent = silent
	return nil
}

func (r *Refresher) evict(ctx context.Context, p peerstore.Peer, mark uint64) {
	removed, err := r.store.DeleteStale(ctx, p, mark)
	switch {
	case err != nil:
		log.Error().Err(err).Str("peer", p.Url).Msg("Failed to delete peer")
	case removed:
		log.Info().Str("peer", p.Url).Msg("Peer is not alive")
	default:
		log.Info().Str("peer", p.Url).Msg("Peer registered again during its check, kept")
	}
}

func (r *Refresher) check(refreshCtx context.Context, p peerstore.Peer) peerState {
	ctx, cancel := context.WithTimeout(refreshCtx, checkTimeout)
	defer cancel()

	info, err := libp2pUtils.ConnectionUrl2AddrInfo(p.Url)
	if err != nil {
		log.Error().Err(err).Str("peer", p.Url).Msg("Failed to check peer")
		return peerUnknown
	}

	// Connect is a no-op on a connection that still looks open, so an open
	// one is pinged, and closed if it is broken to make IsHostAlive dial
	if r.host.Network().Connectedness(info.ID) == network.Connected {
		state := pingPeer(ctx, r.host, info.ID)
		if state == peerAlive || (state == peerSilent && r.silent[p.ID]+1 < maxSilentRefreshes) {
			return state
		}
		if err := r.host.Network().ClosePeer(info.ID); err != nil {
			log.Debug().Err(err).Str("peer", p.Url).Msg("Failed to close peer connection")
		}
	}

	alive, err := libp2pUtils.IsHostAlive(ctx, r.host, p.Url)
	if refreshCtx.Err() != nil {
		return peerUnknown
	}
	if err != nil {
		log.Error().Err(err).Str("peer", p.Url).Msg("Failed to check peer")
		if !errors.Is(err, errorSentinel.ErrLibP2pFailToConnectPeer) {
			return peerUnknown
		}
	}
	if alive {
		return peerAlive
	}
	return peerDead
}

// pingPeer sends one ping over the open connection to p: peerAlive if p
// answered, even just that it has no ping protocol, peerSilent if nothing came
// back in time, peerDead if the connection or stream failed.
func pingPeer(ctx context.Context, h host.Host, p peer.ID) peerState {
	ctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()

	var res ping.Result
	answered := false
	select {
	case res, answered = <-ping.Ping(network.WithNoDial(ctx, "liveness check"), h, p):
	case <-ctx.Done():
	}

	switch {
	case answered && res.Error == nil,
		errors.Is(res.Error, multistream.ErrNotSupported[protocol.ID]{}):
		return peerAlive
	case ctx.Err() != nil:
		return peerSilent
	default:
		return peerDead
	}
}
