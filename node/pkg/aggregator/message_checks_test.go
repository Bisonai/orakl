package aggregator

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/chain/helper"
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

func sendProof(t *testing.T, ctx context.Context, agg *Aggregator, from string, round int32) {
	t.Helper()
	data, err := encodeInner(ProofMessage{RoundID: round, Value: 100, Proof: []byte{1}, Timestamp: time.Now()})
	require.NoError(t, err)
	require.NoError(t, agg.HandleProofMessage(ctx, raft.Message{Type: ProofMsg, SentFrom: from, Data: data}))
}

// Prices and proofs for rounds outside the window kept around the current
// round leave no state, without any trigger pruning it, also on a leader that
// caught up to a peer; rounds inside it are stored (#2869).
func TestRoundStateBoundedUnderFlood(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, role := range []raft.RoleType{raft.Follower, raft.Leader} {
		t.Run(string(role), func(t *testing.T) {
			agg := newRoundTestAggregator(t, ctx, "FLOOD-"+string(role), nil)
			agg.Raft.LeaderID = "leader-peer"
			agg.RoundID = 1000
			wantHigh := int32(1000 + roundLookahead)
			if role == raft.Leader {
				makeLeader(agg)
				agg.peerRoundID = 990
				wantHigh = 1000
			}
			for round := int32(1); round <= 3000; round++ {
				sendPriceData(t, ctx, agg, "rogue-peer", round, 0)
				sendProof(t, ctx, agg, "rogue-peer", round)
			}
			agg.roundPrices.mu.Lock()
			defer agg.roundPrices.mu.Unlock()
			agg.roundProofs.mu.Lock()
			defer agg.roundProofs.mu.Unlock()
			assert.LessOrEqual(t, len(agg.roundPrices.locked), roundHistory+roundLookahead, "price locks")
			assert.LessOrEqual(t, len(agg.roundPrices.prices), roundHistory+roundLookahead, "prices")
			assert.LessOrEqual(t, len(agg.roundProofs.proofs), roundHistory+roundLookahead, "proofs")
			assert.Contains(t, agg.roundPrices.prices, wantHigh)
			assert.Contains(t, agg.roundProofs.proofs, int32(1000+roundLookahead))
		})
	}
}

// A price for a round the leader hasn't triggered yet must not start (and so
// decide) that round (#2869).
func TestLeaderIgnoresPriceForUntriggeredRound(t *testing.T) {
	t.Setenv("P2P_ENCODING", "json")
	ctx := context.Background()
	leader := newRoundTestAggregator(t, ctx, "EARLY-PRICE", nil)
	makeLeader(leader)
	leader.RoundID = 50
	fixes := published(t, ctx, leader, PriceFix)
	sendPriceData(t, ctx, leader, "rogue-peer", 51, 0)
	_, ok := next(fixes, 2*maxLeaderMsgReceiveTimeout)
	assert.False(t, ok, "price fix for a round not triggered yet")
}

// A follower doesn't sign a round stamped far in the future, but signs one
// from a leader with ordinary clock skew, and the next normal round (#2840).
func TestFollowerRefusesFarFutureTimestamp(t *testing.T) {
	t.Setenv("P2P_ENCODING", "json")
	ctx := context.Background()
	signer, err := helper.NewSigner(ctx, helper.WithSignerPk("27894b84849f129e08f37634be4e8ccc4c7267d824eb8cfd285185854ba5b78d"))
	require.NoError(t, err)
	agg := newRoundTestAggregator(t, ctx, "FUTURE-FIX", nil)
	agg.Signer = signer
	agg.Raft.LeaderID = "leader-peer"
	agg.RoundID = 50
	proofs := published(t, ctx, agg, ProofMsg)

	for _, tc := range []struct {
		name  string
		round int32
		ahead time.Duration
		signs bool
	}{
		{"an hour ahead", 50, time.Hour, false},
		{"seconds ahead", 51, 10 * time.Second, true},
		{"on time", 52, 0, true},
	} {
		data, err := encodeInner(PriceFixMessage{RoundID: tc.round, PriceData: 100, Timestamp: time.Now().Add(tc.ahead)})
		require.NoError(t, err)
		require.NoError(t, agg.HandlePriceFixMessage(ctx, raft.Message{Type: PriceFix, SentFrom: "leader-peer", Data: data}))
		msg, ok := next(proofs, 300*time.Millisecond)
		assert.Equal(t, tc.signs, ok, tc.name)
		if ok {
			assert.Equal(t, tc.round, messageRound(t, msg), tc.name)
		}
	}
}
