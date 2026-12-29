package cluster_test

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/aggregator"
	libp2psetup "bisonai.com/orakl/node/pkg/libp2p/setup"
	"bisonai.com/orakl/node/pkg/raft"
	"bisonai.com/orakl/node/pkg/testutil/cluster"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newRogue connects a peer that isn't a node to every node. The returned
// function publishes to feed's topic, signed by the rogue peer whatever
// sentFrom says; rogueID is its own ID.
func newRogue(t *testing.T, c *cluster.Cluster, feed string) (publish func(msgType raft.MessageType, sentFrom string, inner any), rogueID string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h, err := libp2psetup.NewHost(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })
	ps, err := libp2psetup.MakePubsub(ctx, h)
	require.NoError(t, err)
	for _, n := range c.Nodes() {
		require.NoError(t, h.Connect(ctx, peer.AddrInfo{ID: n.ID(), Addrs: n.Host().Addrs()}))
	}
	topic, err := ps.Join(c.Node(0).Raft(feed).Topic.String())
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(topic.ListPeers()) == len(c.Nodes()) }, 10*time.Second, 10*time.Millisecond)

	return func(msgType raft.MessageType, sentFrom string, inner any) {
		t.Helper()
		innerData, err := json.Marshal(inner)
		require.NoError(t, err)
		data, err := json.Marshal(raft.Message{Type: msgType, SentFrom: sentFrom, Data: innerData, Timestamp: time.Now()})
		require.NoError(t, err)
		require.NoError(t, topic.Publish(ctx, data))
	}, h.ID().String()
}

func lastRound(c *cluster.Cluster, feed string) int32 {
	var last int32
	for _, s := range c.Led(feed) {
		last = max(last, s.Round)
	}
	return last
}

// A trigger and a price fix naming the leader but signed by another peer are
// ignored by every node (#2870).
func TestForgedLeaderMessagesIgnored(t *testing.T) {
	t.Parallel()
	const feed, forgedValue = "feed-0", 666
	c := cluster.Start(t, cluster.Options{Nodes: 2, Feeds: []string{feed}})
	leader := waitStable(c)[feed]
	waitLed(t, c, time.Time{}, 2, 10*time.Second)
	publish, _ := newRogue(t, c, feed)

	round := lastRound(c, feed)
	publish(aggregator.Trigger, leader.ID().String(), aggregator.TriggerMessage{LeaderID: leader.ID().String(), RoundID: round + 1000, Timestamp: time.Now()})
	publish(aggregator.PriceFix, leader.ID().String(), aggregator.PriceFixMessage{RoundID: round + 2, PriceData: forgedValue, Timestamp: time.Now()})
	forged := time.Now()

	waitLed(t, c, forged, 4, 10*time.Second)
	assert.Less(t, lastRound(c, feed), round+1000, "nodes adopted the forged trigger's round")
	for _, s := range c.Submissions() {
		assert.NotEqualValues(t, forgedValue, s.Value, "round %d: forged price signed", s.Round)
	}
}

// A peer reporting a huge round doesn't stall the feed (#2884). MaxInt32-1 lets
// the leader trigger MaxInt32 once, so every node adopts it before the leader
// wraps around, and none is left on a normal round to bring it back.
func TestHugeRoundFromPeerKeepsFeedRunning(t *testing.T) {
	t.Parallel()
	const feed = "feed-0"
	c := cluster.Start(t, cluster.Options{Nodes: 2, Feeds: []string{feed}})
	waitStable(c)
	waitLed(t, c, time.Time{}, 2, 10*time.Second)
	publish, rogueID := newRogue(t, c, feed)

	publish(aggregator.PriceData, rogueID, aggregator.PriceDataMessage{RoundID: lastRound(c, feed), PriceData: -1, Timestamp: time.Now(), LatestRoundID: math.MaxInt32 - 1})
	time.Sleep(time.Second) // a round in flight may still finish
	waitLed(t, c, time.Now(), 3, 10*time.Second)
}
