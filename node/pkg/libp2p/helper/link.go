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
	interval    time.Duration // between checks
	grace       time.Duration // how long a peer must be missing before a repair
	trackAfter  time.Duration // a peer never seen in our topics is tracked once connected this long
	cooldown    time.Duration // between repairs of one peer; doubles per repair that didn't help
	maxCooldown time.Duration
	maxRepairs  int           // repairs that didn't help before giving up on a peer until it is listed again
	redial      time.Duration // wait between closing a peer and dialing it again
}

var defaultLinkTiming = linkTiming{
	interval:    2 * time.Second,
	grace:       30 * time.Second,
	trackAfter:  2 * time.Minute,
	cooldown:    time.Minute,
	maxCooldown: 30 * time.Minute,
	maxRepairs:  5,
	redial:      time.Second,
}

type linkState struct {
	seen           bool      // once listed in most of our topics
	connectedSince time.Time // zero: not connected at the last check
	lastConnected  time.Time
	missingSince   time.Time // zero: not missing
	lastRepair     time.Time // zero: never repaired
	repairs        int       // repairs since it was last listed in most of our topics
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
		for _, p := range a.checkLinks(links, time.Now(), func() bool { return a.bootReachable(ctx) }) {
			a.repairLink(ctx, p)
			if ctx.Err() != nil {
				return
			}
		}
	}
}

// isOracle reports whether p runs gossipsub, as every node does and the boot
// API host doesn't.
func (a *App) isOracle(p peer.ID) bool {
	protocols, err := a.Host.Peerstore().GetProtocols(p)
	if err != nil {
		return false
	}
	for _, proto := range pubsub.GossipSubDefaultProtocols {
		if slices.Contains(protocols, proto) {
			return true
		}
	}
	return false
}

// bootReachable reports whether a boot API sync works now. A repair closes the
// connection; without the boot API only a direct dial, from one side, can
// bring it back, so a one-way link is better than none. The sync is the one
// the reconnect worker runs: it dials no connected peer.
func (a *App) bootReachable(ctx context.Context) bool {
	if _, err := a.reconnect(ctx, a.Host); err != nil {
		log.Warn().Err(err).Str("Player", "Libp2pHelper").Msg("boot API unreachable, link repair postponed")
		return false
	}
	return true
}

// checkLinks updates links and returns the peers to repair; canRepair is
// asked once before the first repair of a check. A connected oracle
// peer is checked once it was listed in most of our topics, or once connected
// for trackAfter, so one still starting up is left alone. Most, not all:
// node configs can differ, and a peer that joins one topic announces only that
// one.
func (a *App) checkLinks(links map[peer.ID]*linkState, now time.Time, canRepair func() bool) []peer.ID {
	t := a.linkTiming
	dup := 0
	for _, p := range a.Host.Network().Peers() {
		direct := 0
		for _, c := range a.Host.Network().ConnsToPeer(p) {
			if !c.Stat().Limited {
				direct++
			}
		}
		if direct > 1 {
			dup++
		}
		if _, ok := links[p]; !ok && a.hasConn(p) && a.isOracle(p) {
			links[p] = &linkState{}
		}
	}
	metrics.SetP2PPeersDuplicateConns(dup)

	topics := a.pubsub.GetTopics()
	listed := make(map[peer.ID]int)
	for _, topic := range topics {
		for _, p := range a.pubsub.ListPeers(topic) {
			listed[p]++
		}
	}

	var repair []peer.ID
	missing := 0
	repairOK := -1 // canRepair not asked yet
	for p, l := range links {
		if !a.hasConn(p) { // the reconnect worker's job
			l.connectedSince, l.missingSince = time.Time{}, time.Time{}
			if now.Sub(l.lastConnected) > t.maxCooldown {
				delete(links, p)
			}
			continue
		}
		l.lastConnected = now
		if l.connectedSince.IsZero() {
			l.connectedSince = now
		}
		if len(topics) == 0 { // not started, or stopped
			l.missingSince = time.Time{}
			continue
		}
		if 2*listed[p] > len(topics) {
			l.seen, l.missingSince, l.repairs = true, time.Time{}, 0
			continue
		}
		if !l.seen && now.Sub(l.connectedSince) < t.trackAfter {
			continue
		}
		missing++
		if l.missingSince.IsZero() {
			l.missingSince = now
		}
		if now.Sub(l.missingSince) < t.grace {
			continue
		}
		if l.repairs >= t.maxRepairs {
			continue // logged at the last repair
		}
		if !l.lastRepair.IsZero() && now.Sub(l.lastRepair) < cooldownAfter(t, l.repairs) {
			continue
		}
		if repairOK < 0 {
			repairOK = 0
			if canRepair == nil || canRepair() {
				repairOK = 1
			}
		}
		if repairOK == 0 {
			continue // keeps missingSince: retried at the next check
		}
		l.lastRepair, l.missingSince = now, time.Time{}
		l.repairs++
		if l.repairs == t.maxRepairs {
			log.Warn().Str("Player", "Libp2pHelper").Str("peer", p.String()).Int("repairs", l.repairs).Msg("last link repair for peer until it is back in our topics")
		}
		repair = append(repair, p)
	}
	metrics.SetP2PPeersMissingTopics(missing)
	return repair
}

// cooldownAfter is the wait after n repairs that didn't bring the peer back:
// a peer that stays missing (e.g. it runs other feeds) is not cut every minute.
func cooldownAfter(t linkTiming, n int) time.Duration {
	d := t.cooldown
	for i := 1; i < n && d < t.maxCooldown; i++ {
		d *= 2
	}
	return min(d, t.maxCooldown)
}

// repairLink replaces the connections to p. One side dials, as with any
// reconnect (dialsFirst): dialing from both leaves two connections. It dials p
// directly, as the boot API the reconnect worker needs may be down; the worker
// covers a failed dial.
func (a *App) repairLink(ctx context.Context, p peer.ID) {
	log.Warn().Str("Player", "Libp2pHelper").Str("peer", p.String()).Int("conns", len(a.Host.Network().ConnsToPeer(p))).Msg("connected peer missing from topics, reconnecting")
	metrics.RecordP2PLinkRepair()
	if a.onRepair != nil {
		a.onRepair(p)
	}
	info := peer.AddrInfo{ID: p, Addrs: slices.Clone(a.Host.Peerstore().Addrs(p))}
	if err := a.Host.Network().ClosePeer(p); err != nil {
		log.Warn().Err(err).Str("Player", "Libp2pHelper").Str("peer", p.String()).Msg("failed to close peer")
	}
	// let both sides process the disconnect before the new connection
	wait := a.linkTiming.redial
	if !a.dialsFirst(p) {
		wait = max(wait, a.yieldDelay)
	}
	if !sleepCtx(ctx, wait) || a.hasConn(p) {
		return
	}
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := a.Host.Connect(dialCtx, info); err != nil && ctx.Err() == nil {
		log.Warn().Err(err).Str("Player", "Libp2pHelper").Str("peer", p.String()).Msg("redial failed, left to the reconnect worker")
	}
}
