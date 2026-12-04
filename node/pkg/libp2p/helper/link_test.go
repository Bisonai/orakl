package helper

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/bus"
	"bisonai.com/orakl/node/pkg/libp2p/setup"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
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
	app.linkTiming = timing
	app.onRepair = func(peer.ID) { repairs.Add(1) }
	app.WatchLinks(a.ps)
	require.NoError(t, dial(ctx, a.h, b.h))
	require.NoError(t, app.Run(ctx))
	return a, b, repairs
}

var fastTiming = linkTiming{interval: 20 * time.Millisecond, grace: 300 * time.Millisecond, cooldown: 2 * time.Second, redial: 200 * time.Millisecond}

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

func TestLinkRepairCooldown(t *testing.T) {
	a, b, _ := watchedPair(t, linkTiming{interval: time.Hour, grace: time.Second, cooldown: time.Minute}, func(a, b *linkNode) { a.join(t); b.join(t) })
	waitListed(t, a, b)
	app := New(bus.New(10), a.h)
	app.WatchLinks(a.ps)
	app.linkTiming = linkTiming{grace: 10 * time.Second, cooldown: time.Minute}
	links := map[peer.ID]*linkState{}
	now := time.Now()
	at := func(d time.Duration) int { return len(app.checkLinks(links, now.Add(d))) }

	require.Zero(t, at(0))
	resetStreams(t, a, b)
	require.Eventually(t, func() bool { return a.lists(b.h.ID()) == 0 }, 2*time.Second, time.Millisecond)
	require.Zero(t, at(time.Second))
	require.Zero(t, at(10*time.Second), "within the grace")
	require.Equal(t, 1, at(11*time.Second))
	// still broken: no second repair before the cooldown
	require.Zero(t, at(12*time.Second))
	require.Zero(t, at(60*time.Second))
	require.Equal(t, 1, at(71*time.Second))

	require.NoError(t, a.h.Network().ClosePeer(b.h.ID()))
	require.Zero(t, at(80*time.Second))
	require.Len(t, links, 1)
	require.Zero(t, at(200*time.Second))
	require.Empty(t, links, "a gone peer is forgotten")
}
