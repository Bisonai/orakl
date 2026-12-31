package helper

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/bus"
	"bisonai.com/orakl/node/pkg/libp2p/setup"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/event"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
)

var testTopics = []string{"a", "b", "c"}

type linkNode struct {
	h    host.Host
	ps   *pubsub.PubSub
	subs []*pubsub.Subscription
	tops []*pubsub.Topic
}

func newLinkNode(t *testing.T, ctx context.Context) *linkNode {
	t.Helper()
	h := newHost(t)
	ps, err := setup.MakePubsub(ctx, h)
	require.NoError(t, err)
	return &linkNode{h: h, ps: ps}
}

func (n *linkNode) join(t *testing.T) {
	t.Helper()
	for _, name := range testTopics {
		topic, err := n.ps.Join(name)
		require.NoError(t, err)
		sub, err := topic.Subscribe()
		require.NoError(t, err)
		n.tops, n.subs = append(n.tops, topic), append(n.subs, sub)
	}
}

func (n *linkNode) lists(p peer.ID) int {
	listed := 0
	for _, topic := range testTopics {
		if slices.Contains(n.ps.ListPeers(topic), p) {
			listed++
		}
	}
	return listed
}

// watchedPair connects a and b; a's links are watched. The reconnect fake
// dials nothing, so only the link watcher can bring the peer back.
func watchedPair(t *testing.T, timing linkTiming, join func(a, b *linkNode)) (a, b *linkNode, repairs *atomic.Int32) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	a, b = newLinkNode(t, ctx), newLinkNode(t, ctx)
	repairs = &atomic.Int32{}
	join(a, b)
	app := New(bus.New(10), a.h)
	app.reconnect = (&callRecorder{}).knows(b.h.ID())
	app.bootCheck = func(context.Context, host.Host) error { return nil }
	app.linkTiming = timing
	app.yieldDelay = 300 * time.Millisecond
	app.onRepair = func(peer.ID) { repairs.Add(1) }
	app.WatchLinks(a.ps)
	require.NoError(t, dial(ctx, a.h, b.h))
	require.NoError(t, app.Run(ctx))
	return a, b, repairs
}

var fastTiming = linkTiming{interval: 20 * time.Millisecond, grace: 300 * time.Millisecond, trackAfter: 5 * time.Second, cooldown: 2 * time.Second, maxCooldown: 8 * time.Second, maxRepairs: 5, redial: 200 * time.Millisecond}

// resetStreams resets the pubsub streams from a to b, the connection stays up.
func resetStreams(t *testing.T, a, b *linkNode) {
	t.Helper()
	reset := 0
	for _, c := range b.h.Network().ConnsToPeer(a.h.ID()) {
		for _, s := range c.GetStreams() {
			if s.Stat().Direction == network.DirInbound && strings.Contains(string(s.Protocol()), "meshsub") {
				_ = s.Reset()
				reset++
			}
		}
	}
	require.Positive(t, reset)
}

func waitListed(t *testing.T, a, b *linkNode) {
	t.Helper()
	require.Eventually(t, func() bool {
		return a.lists(b.h.ID()) == len(testTopics) && b.lists(a.h.ID()) == len(testTopics)
	}, 10*time.Second, 10*time.Millisecond)
	time.Sleep(5 * fastTiming.interval) // seen by the watcher
}

func TestOneWayLinkRepaired(t *testing.T) {
	a, b, repairs := watchedPair(t, fastTiming, func(a, b *linkNode) { a.join(t); b.join(t) })
	waitListed(t, a, b)

	resetStreams(t, a, b)
	require.Eventually(t, func() bool { return a.lists(b.h.ID()) == 0 }, 2*time.Second, time.Millisecond)
	require.Equal(t, network.Connected, a.h.Network().Connectedness(b.h.ID()))

	waitListed(t, a, b)
	require.EqualValues(t, 1, repairs.Load())

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			_ = a.tops[0].Publish(ctx, []byte("x"))
			time.Sleep(50 * time.Millisecond)
		}
	}()
	msg, err := b.subs[0].Next(ctx)
	require.NoError(t, err, "b must hear a again")
	require.Equal(t, a.h.ID(), msg.GetFrom())

	time.Sleep(fastTiming.cooldown)
	require.EqualValues(t, 1, repairs.Load(), "a healthy link is left alone")
}

func TestLinkNotRepairedBeforePeerJoinedTopics(t *testing.T) {
	a, b, repairs := watchedPair(t, fastTiming, func(a, _ *linkNode) { a.join(t) })
	time.Sleep(4 * fastTiming.grace)
	require.Zero(t, repairs.Load(), "peer still starting up")
	b.join(t)
	waitListed(t, a, b)
	require.Zero(t, repairs.Load())
}

func TestLinkNotRepairedWithoutOwnTopics(t *testing.T) {
	a, b, repairs := watchedPair(t, fastTiming, func(a, b *linkNode) { a.join(t); b.join(t) })
	waitListed(t, a, b)
	for i := range a.subs { // as on shutdown
		a.subs[i].Cancel()
		require.Eventually(t, func() bool { return a.tops[i].Close() == nil }, time.Second, 10*time.Millisecond)
	}
	time.Sleep(4 * fastTiming.grace)
	require.Zero(t, repairs.Load())
}

func TestLinkNotRepairedOnPartialLeaveOrShortGap(t *testing.T) {
	a, b, repairs := watchedPair(t, fastTiming, func(a, b *linkNode) { a.join(t); b.join(t) })
	waitListed(t, a, b)
	b.subs[0].Cancel() // one feed removed on the peer
	time.Sleep(3 * fastTiming.grace)
	require.Zero(t, repairs.Load())

	b.subs[1].Cancel() // aggregator refresh: all gone, back within the grace
	b.subs[2].Cancel()
	time.Sleep(fastTiming.grace / 3)
	for i := range b.tops {
		sub, err := b.tops[i].Subscribe()
		require.NoError(t, err)
		b.subs[i] = sub
	}
	time.Sleep(3 * fastTiming.grace)
	require.Zero(t, repairs.Load())
}

// checker returns an app for driving checkLinks of a by hand at fake times.
func checker(a *linkNode) (at func(time.Duration) int, links map[peer.ID]*linkState) {
	return checkerWith(newChecker(a), nil)
}

func checkerWith(app *App, canRepair func() bool) (at func(time.Duration) int, links map[peer.ID]*linkState) {
	links = map[peer.ID]*linkState{}
	now := time.Now()
	return func(d time.Duration) int { return len(app.checkLinks(links, now.Add(d), canRepair)) }, links
}

func newChecker(a *linkNode) *App {
	app := New(bus.New(10), a.h)
	app.WatchLinks(a.ps)
	app.linkTiming = linkTiming{grace: 10 * time.Second, trackAfter: 2 * time.Minute, cooldown: time.Minute, maxCooldown: 4 * time.Minute, maxRepairs: 10}
	return app
}

var idle = linkTiming{interval: time.Hour, grace: time.Hour, trackAfter: time.Hour, cooldown: time.Hour, maxCooldown: time.Hour, maxRepairs: 1}

func TestLinkRepairCooldown(t *testing.T) {
	a, b, _ := watchedPair(t, idle, func(a, b *linkNode) { a.join(t); b.join(t) })
	waitListed(t, a, b)
	at, links := checker(a)

	require.Zero(t, at(0))
	resetStreams(t, a, b)
	require.Eventually(t, func() bool { return a.lists(b.h.ID()) == 0 }, 2*time.Second, time.Millisecond)
	require.Zero(t, at(time.Second))
	require.Zero(t, at(10*time.Second), "within the grace")
	require.Equal(t, 1, at(11*time.Second))
	// still missing: the cooldown doubles per repair that didn't help, up to the max
	require.Zero(t, at(12*time.Second))
	require.Zero(t, at(70*time.Second))
	require.Equal(t, 1, at(71*time.Second))
	require.Zero(t, at(72*time.Second)) // missing again: the grace restarts
	require.Zero(t, at(190*time.Second))
	require.Equal(t, 1, at(191*time.Second))
	require.Zero(t, at(192*time.Second))
	require.Zero(t, at(430*time.Second))
	require.Equal(t, 1, at(431*time.Second))
	require.Zero(t, at(432*time.Second))
	require.Zero(t, at(670*time.Second))
	require.Equal(t, 1, at(671*time.Second), "capped at the max cooldown")

	require.NoError(t, a.h.Network().ClosePeer(b.h.ID()))
	require.Zero(t, at(680*time.Second))
	require.Len(t, links, 1)
	require.Zero(t, at(1000*time.Second))
	require.Empty(t, links, "a gone peer is forgotten")
}

func TestLinkRepairCooldownResetsWhenListedAgain(t *testing.T) {
	a, b, _ := watchedPair(t, idle, func(a, b *linkNode) { a.join(t); b.join(t) })
	waitListed(t, a, b)
	at, links := checker(a)
	require.Zero(t, at(0))
	links[b.h.ID()].repairs = 3
	require.Zero(t, at(time.Second))
	require.Zero(t, links[b.h.ID()].repairs)
}

func TestUnseenPeerTrackedAfterConnectedLong(t *testing.T) {
	a, b, _ := watchedPair(t, idle, func(a, _ *linkNode) { a.join(t) })
	boot := newHost(t) // no gossipsub, like the boot API host
	require.NoError(t, dial(context.Background(), a.h, boot))
	app := newChecker(a)
	require.Eventually(t, func() bool { return app.isOracle(b.h.ID()) }, 5*time.Second, 10*time.Millisecond)
	at, links := checker(a)

	require.Zero(t, at(0))
	require.Zero(t, at(119*time.Second), "may still be starting up")
	require.Zero(t, at(121*time.Second))
	require.Equal(t, 1, at(131*time.Second), "connected 2 min, never in our topics")
	require.NotContains(t, links, boot.ID(), "non-oracle peers are not tracked")
}

func TestLinkRepairStopsAfterMaxRepairs(t *testing.T) {
	a, b, _ := watchedPair(t, idle, func(a, b *linkNode) { a.join(t); b.join(t) })
	waitListed(t, a, b)
	app := newChecker(a)
	app.linkTiming.maxRepairs = 2
	at, links := checkerWith(app, nil)

	require.Zero(t, at(0))
	resetStreams(t, a, b)
	require.Eventually(t, func() bool { return a.lists(b.h.ID()) == 0 }, 2*time.Second, time.Millisecond)
	require.Zero(t, at(time.Second))
	require.Equal(t, 1, at(11*time.Second))
	require.Zero(t, at(12*time.Second))
	require.Equal(t, 1, at(72*time.Second))
	require.Zero(t, at(73*time.Second))
	require.Zero(t, at(time.Hour), "gave up on the peer")
	require.Zero(t, at(2*time.Hour))
	require.Equal(t, 2, links[b.h.ID()].repairs)
}

func TestLinkRepairPostponedWhileBootAPIDown(t *testing.T) {
	a, b, _ := watchedPair(t, idle, func(a, b *linkNode) { a.join(t); b.join(t) })
	waitListed(t, a, b)
	bootUp := false
	asked := 0
	at, links := checkerWith(newChecker(a), func() bool { asked++; return bootUp })

	require.Zero(t, at(0))
	resetStreams(t, a, b)
	require.Eventually(t, func() bool { return a.lists(b.h.ID()) == 0 }, 2*time.Second, time.Millisecond)
	require.Zero(t, at(time.Second))
	require.Zero(t, asked, "not asked within the grace")
	require.Zero(t, at(11*time.Second), "boot API down: a one-way link beats none")
	require.Zero(t, at(20*time.Second))
	require.Equal(t, 2, asked)
	require.Zero(t, links[b.h.ID()].repairs)
	bootUp = true
	require.Equal(t, 1, at(21*time.Second))
}

func TestDialsFirstFollowsLastDialer(t *testing.T) {
	h1, h2 := newHost(t), newHost(t)
	lo, hi := h1, h2
	if hi.ID() < lo.ID() {
		lo, hi = hi, lo
	}
	appLo, appHi := New(bus.New(10), lo), New(bus.New(10), hi)
	require.True(t, appLo.dialsFirst(hi.ID()), "no history: lower ID")
	require.False(t, appHi.dialsFirst(lo.ID()))

	// the higher ID opens the connection (e.g. it started later), so it
	// dials first from then on, also after the connection closes
	require.NoError(t, dial(context.Background(), hi, lo))
	require.Eventually(t, func() bool { return appHi.dialsFirst(lo.ID()) && !appLo.dialsFirst(hi.ID()) }, 2*time.Second, 5*time.Millisecond)
	require.NoError(t, hi.Network().ClosePeer(lo.ID()))
	require.Eventually(t, func() bool { return len(lo.Network().ConnsToPeer(hi.ID())) == 0 }, 2*time.Second, 5*time.Millisecond)
	require.True(t, appHi.dialsFirst(lo.ID()))
	require.False(t, appLo.dialsFirst(hi.ID()))
}

// TestDialsFirstAgreesAfterClosingDuplicates: closes of parallel connections
// reach each side in its own order, so only opens decide who dials first.
func TestDialsFirstAgreesAfterClosingDuplicates(t *testing.T) {
	h1, h2 := newHost(t), newHost(t)
	app1, app2 := New(bus.New(10), h1), New(bus.New(10), h2)
	dups := 0
	for i := 0; i < 300 && dups < 10; i++ {
		// both dial at once, which can leave two connections
		var wg sync.WaitGroup
		for _, d := range [][2]host.Host{{h1, h2}, {h2, h1}} {
			wg.Add(1)
			go func(from, to host.Host) {
				defer wg.Done()
				_ = dial(context.Background(), from, to)
			}(d[0], d[1])
		}
		wg.Wait()
		time.Sleep(20 * time.Millisecond) // late notifications
		dirs := map[network.Direction]bool{}
		for _, c := range h1.Network().ConnsToPeer(h2.ID()) {
			dirs[c.Stat().Direction] = true
		}
		if len(dirs) == 2 { // connections both ways
			dups++
		}
		require.NoError(t, h1.Network().ClosePeer(h2.ID()))
		require.Eventually(t, func() bool { return len(h2.Network().ConnsToPeer(h1.ID())) == 0 }, 2*time.Second, time.Millisecond)
		time.Sleep(20 * time.Millisecond)
		require.NotEqual(t, app1.dialsFirst(h2.ID()), app2.dialsFirst(h1.ID()), "run %d: exactly one side dials first", i)
	}
	if dups == 0 { // timing dependent: some runners never race both dials
		t.Skip("no run left connections both ways; nothing to check")
	}
	t.Logf("%d runs with connections both ways", dups)
}

func TestMayDialLowerIDFirst(t *testing.T) {
	h1, h2 := newHost(t), newHost(t)
	lo, hi := h1, h2
	if hi.ID() < lo.ID() {
		lo, hi = hi, lo
	}
	appLo, appHi := New(bus.New(10), lo), New(bus.New(10), hi)
	appLo.yieldDelay, appHi.yieldDelay = 200*time.Millisecond, 200*time.Millisecond
	appHi.SeedPending([]peer.ID{lo.ID()}) // listed, its dial failed
	require.True(t, appHi.mayDial(lo.ID()), "never lost: dial")
	for _, app := range []*App{appLo, appHi} {
		other := lo.ID()
		if app == appLo {
			other = hi.ID()
		}
		app.handleDisconnectEvent(event.EvtPeerConnectednessChanged{Peer: other, Connectedness: network.NotConnected})
	}
	require.True(t, appLo.mayDial(hi.ID()))
	require.False(t, appHi.mayDial(lo.ID()), "higher ID yields")
	time.Sleep(250 * time.Millisecond)
	require.True(t, appHi.mayDial(lo.ID()), "lower ID didn't dial in time")
}
