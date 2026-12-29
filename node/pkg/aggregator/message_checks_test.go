package aggregator

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/raft"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func currentRound(agg *Aggregator) int32 {
	agg.mu.RLock()
	defer agg.mu.RUnlock()
	return agg.RoundID
}

func makeLeader(agg *Aggregator) {
	agg.Raft.Role = raft.Leader
	agg.Raft.LeaderID = agg.Raft.GetHostId()
}

// requireRoundsFixed leads two rounds with one peer price each: both must have
// a positive round ID and get a price fix.
func requireRoundsFixed(t *testing.T, ctx context.Context, leader *Aggregator, latest int32) {
	t.Helper()
	fixes := published(t, ctx, leader, PriceFix)
	for i := 0; i < 2; i++ {
		require.NoError(t, leader.LeaderJob(ctx))
		round := currentRound(leader)
		sendPriceData(t, ctx, leader, "peer", round, latest)
		fix, ok := next(fixes, time.Second)
		require.True(t, ok, "no price fix for round %d: feed stalled", round)
		assert.Equal(t, round, messageRound(t, fix))
		assert.Positive(t, round)
	}
}

// A leader's trigger with a round no feed can have reached is not adopted or
// persisted, so this node can still lead the feed afterwards (#2711).
func TestHugeTriggerRoundRejected(t *testing.T) {
	t.Setenv("P2P_ENCODING", "json")
	ctx := context.Background()
	st := openRoundState(t, filepath.Join(t.TempDir(), "node.db"))
	agg := newRoundTestAggregator(t, ctx, "HUGE-TRIGGER", newRoundPersister(st))
	agg.RoundID = 50
	agg.Raft.LeaderID = "leader-peer"
	seedRounds(agg, roundRange(41, 50)...)

	require.NoError(t, sendTrigger(t, ctx, agg, "leader-peer", math.MaxInt32))
	assert.Equal(t, int32(50), currentRound(agg))
	assertRounds(t, agg, roundRange(41, 50))
	require.NoError(t, agg.rounds.Flush(ctx))
	assert.LessOrEqual(t, storedRound(t, st, agg.Name), int32(50), "persisted")

	// the peer follows this node now and reports this node's own round
	makeLeader(agg)
	requireRoundsFixed(t, ctx, agg, currentRound(agg))
}

// A peer reporting a round no feed can have reached doesn't move the leader:
// the feed keeps running, also while the peer keeps reporting it, and the
// peer's price counts (#2884).
func TestHugeLatestRoundIDKeepsFeedRunning(t *testing.T) {
	t.Setenv("P2P_ENCODING", "json")
	ctx := context.Background()
	for _, latest := range []int32{math.MaxInt32, math.MaxInt32 - 1} {
		leader := newRoundTestAggregator(t, ctx, "HUGE-LATEST", nil)
		makeLeader(leader)
		leader.RoundID = 50
		leader.roundPrices.locked[50] = true // done, no price fix to come
		sendPriceData(t, ctx, leader, "peer", 50, latest)
		requireRoundsFixed(t, ctx, leader, latest)
		assert.Equal(t, int32(52), currentRound(leader))
	}
}

// A node whose stored round is already implausibly high still handles its own
// triggers: ignoring them would stall every feed it leads.
func TestLeaderKeepsLeadingFromImplausibleStoredRound(t *testing.T) {
	const stored = 1_500_000_000
	t.Setenv("P2P_ENCODING", "json")
	ctx := context.Background()
	leader := newRoundTestAggregator(t, ctx, "STORED-HUGE", nil)
	makeLeader(leader)
	leader.RoundID = stored
	prices := published(t, ctx, leader, PriceData)
	require.NoError(t, leader.LeaderJob(ctx))
	require.NoError(t, sendTrigger(t, ctx, leader, leader.Raft.GetHostId(), stored+1))
	msg, ok := next(prices, time.Second)
	require.True(t, ok, "own trigger ignored")
	assert.Equal(t, int32(stored+1), messageRound(t, msg))
}

// A node on a fresh state joining a feed that ran for years catches up in one
// step, as follower and as leader.
func TestFreshNodeCatchesUpYearsOfRounds(t *testing.T) {
	const years = 200_000_000 // rounds: ~2.5 years at 400 ms
	t.Setenv("P2P_ENCODING", "json")
	ctx := context.Background()

	follower := newRoundTestAggregator(t, ctx, "YEARS-FOLLOWER", nil)
	follower.Raft.LeaderID = "leader-peer"
	require.NoError(t, sendTrigger(t, ctx, follower, "leader-peer", years))
	assert.Equal(t, int32(years), currentRound(follower))

	leader := newRoundTestAggregator(t, ctx, "YEARS-LEADER", nil)
	makeLeader(leader)
	require.NoError(t, leader.LeaderJob(ctx))
	sendPriceData(t, ctx, leader, "peer", 2, years)
	assert.Equal(t, int32(years), currentRound(leader))
	requireRoundsFixed(t, ctx, leader, years)
}
