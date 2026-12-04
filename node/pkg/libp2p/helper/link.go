package helper

import (
	"context"
	"slices"
	"time"

	"bisonai.com/orakl/node/pkg/metrics"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/rs/zerolog/log"
)

// linkTiming is injectable for tests.
type linkTiming struct {
	interval time.Duration // between checks
	grace    time.Duration // how long a peer must be missing before a repair
	cooldown time.Duration // between repairs of one peer
	redial   time.Duration // wait between closing a peer and dialing it again
}

var defaultLinkTiming = linkTiming{
	interval: 2 * time.Second,
	grace:    10 * time.Second,
	cooldown: time.Minute,
	redial:   time.Second,
}

type linkState struct {
	lastConnected time.Time
	missingSince  time.Time // zero: not missing
	lastRepair    time.Time // zero: never repaired
}

// WatchLinks makes Run repair one-way links: when only our outbound pubsub
// stream to a connected peer dies, pubsub drops the peer from every topic and
// the peer never announces them again (libp2p/go-libp2p-pubsub#734), so we
// hear it but send it nothing until the connection is replaced. Both nodes can
// then lead the same feeds (#3091). Call it before Run.
func (a *App) WatchLinks(ps *pubsub.PubSub) {
	a.pubsub = ps
}

func (a *App) linkWatcher(ctx context.Context) {
	ticker := time.NewTicker(a.linkTiming.interval)
	defer ticker.Stop()
	links := make(map[peer.ID]*linkState)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		for _, p := range a.checkLinks(links, time.Now()) {
			a.repairLink(ctx, p)
			if ctx.Err() != nil {
				return
			}
		}
	}
}

// checkLinks updates links and returns the peers to repair. Only peers once
// listed in most of our topics are tracked, so a peer still starting up (or
// one without our topics) is never repaired. Most, not all: node configs can
// differ, and a peer that joins one topic announces only that one.
func (a *App) checkLinks(links map[peer.ID]*linkState, now time.Time) []peer.ID {
	topics := a.pubsub.GetTopics()
	if len(topics) == 0 { // not started, or stopped
		for _, l := range links {
			l.missingSince = time.Time{}
		}
		metrics.SetP2PPeersMissingTopics(0)
		return nil
	}
	listed := make(map[peer.ID]int)
	for _, topic := range topics {
		for _, p := range a.pubsub.ListPeers(topic) {
			listed[p]++
		}
	}
	for p, n := range listed {
		if _, ok := links[p]; !ok && 2*n > len(topics) {
			links[p] = &linkState{}
		}
	}

	var repair []peer.ID
	missing := 0
	for p, l := range links {
		if !a.hasConn(p) { // the reconnect worker's job
			l.missingSince = time.Time{}
			if now.Sub(l.lastConnected) > a.linkTiming.cooldown {
				delete(links, p)
			}
			continue
		}
		l.lastConnected = now
		if 2*listed[p] > len(topics) {
			l.missingSince = time.Time{}
			continue
		}
		missing++
		if l.missingSince.IsZero() {
			l.missingSince = now
		}
		if now.Sub(l.missingSince) < a.linkTiming.grace {
			continue
		}
		if !l.lastRepair.IsZero() && now.Sub(l.lastRepair) < a.linkTiming.cooldown {
			continue
		}
		l.lastRepair = now
		l.missingSince = time.Time{}
		repair = append(repair, p)
	}
	metrics.SetP2PPeersMissingTopics(missing)
	return repair
}

// repairLink replaces the connections to p. It dials p itself, as the boot API
// the reconnect worker needs may be down; the worker covers a failed dial.
func (a *App) repairLink(ctx context.Context, p peer.ID) {
	log.Warn().Str("Player", "Libp2pHelper").Str("peer", p.String()).Msg("connected peer missing from topics, reconnecting")
	metrics.RecordP2PLinkRepair()
	if a.onRepair != nil {
		a.onRepair(p)
	}
	info := peer.AddrInfo{ID: p, Addrs: slices.Clone(a.Host.Peerstore().Addrs(p))}
	if err := a.Host.Network().ClosePeer(p); err != nil {
		log.Warn().Err(err).Str("Player", "Libp2pHelper").Str("peer", p.String()).Msg("failed to close peer")
	}
	// let both sides process the disconnect before the new connection
	if !sleepCtx(ctx, a.linkTiming.redial) {
		return
	}
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := a.Host.Connect(dialCtx, info); err != nil && ctx.Err() == nil {
		log.Warn().Err(err).Str("Player", "Libp2pHelper").Str("peer", p.String()).Msg("redial failed, left to the reconnect worker")
	}
}
