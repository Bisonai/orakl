package raft

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	libp2psetup "bisonai.com/orakl/node/pkg/libp2p/setup"
	"bisonai.com/orakl/node/pkg/metrics"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// time for a cluster to elect: missed heartbeats, election timers, cooldowns
// and split votes, with room for a loaded CI runner
const testElectionWait = 30 * time.Second

func TestVotesNeeded(t *testing.T) {
	for peers, want := range map[int]int{0: 1, 1: 2, 2: 2, 3: 3, 4: 3, 5: 4} {
		assert.Equal(t, want, votesNeeded(peers), "%d peers", peers)
	}
}

func requestVoteFrom(t *testing.T, candidate string, term int) Message {
	t.Helper()
	data, err := encodeInner(RequestVoteMessage{Term: term})
	require.NoError(t, err)
	return Message{Type: RequestVote, SentFrom: candidate, Data: data}
}

func voteState(node *Raft) (term int, votedFor string, role RoleType) {
	node.Mutex.Lock()
	defer node.Mutex.Unlock()
	return node.Term, node.VotedFor, node.Role
}

func TestRequestVoteIgnoredWhileLeaderHeard(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	node, _ := newLeaderLoopNode(ctx, t)
	leader, candidate := testPeerID(t), testPeerID(t)
	require.NoError(t, node.handleMessage(ctx, heartbeatFrom(t, leader, 3)))

	require.NoError(t, node.handleMessage(ctx, requestVoteFrom(t, candidate, 4)))
	term, votedFor, role := voteState(node)
	assert.Equal(t, 3, term, "term adopted from a disruptive candidate")
	assert.Empty(t, votedFor)
	assert.Equal(t, Follower, role)

	// the leader is silent past the minimum election timeout
	time.Sleep(node.minElectionTimeout() + testLeaderInterval)
	require.NoError(t, node.handleMessage(ctx, requestVoteFrom(t, candidate, 4)))
	term, votedFor, _ = voteState(node)
	assert.Equal(t, 4, term)
	assert.Equal(t, candidate, votedFor)
}

// A leader-only message holds off a vote, so stickiness survives sparser
// heartbeats (#2747). Messages any node sends (votes, price data) don't: a
// deposed leader still sends them.
func TestRequestVoteStickinessCountsLeaderMessages(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for name, tc := range map[string]struct {
		msgType MessageType
		granted bool
	}{
		"trigger":   {"trigger", false},
		"priceData": {"priceData", true},
		"replyVote": {ReplyVote, true},
	} {
		t.Run(name, func(t *testing.T) {
			node, _ := newLeaderLoopNode(ctx, t)
			node.HandleCustomMessage = func(context.Context, Message) error { return nil }
			node.LeaderMessageTypes = map[MessageType]bool{"trigger": true}
			leader, candidate := testPeerID(t), testPeerID(t)
			require.NoError(t, node.handleMessage(ctx, heartbeatFrom(t, leader, 3)))

			time.Sleep(node.minElectionTimeout() + testLeaderInterval)
			data, err := encodeInner(ReplyRequestVoteMessage{VoteGranted: true, LeaderID: candidate})
			require.NoError(t, err)
			require.NoError(t, node.handleMessage(ctx, Message{Type: tc.msgType, SentFrom: leader, Data: data}))
			require.NoError(t, node.handleMessage(ctx, requestVoteFrom(t, candidate, 4)))

			term, votedFor, _ := voteState(node)
			if tc.granted {
				assert.Equal(t, 4, term)
				assert.Equal(t, candidate, votedFor)
			} else {
				assert.Equal(t, 3, term)
				assert.Empty(t, votedFor)
			}
		})
	}
}

// leaveOf records the leader's leave of the topic on node, ago in the past.
func leaveOf(t *testing.T, node *Raft, leader string, ago time.Duration) {
	t.Helper()
	id, err := peer.Decode(leader)
	require.NoError(t, err)
	node.markDeparted(id, true)
	node.departed.Store(leader, &departure{at: int64(time.Since(leaderClockEpoch) - ago)})
}

// lateLeaderMessages handles a heartbeat and a trigger the leader sent before
// it left, delivered after the leave.
func lateLeaderMessages(ctx context.Context, t *testing.T, node *Raft, leader string, term int) {
	t.Helper()
	require.NoError(t, node.handleMessage(ctx, heartbeatFrom(t, leader, term)))
	require.NoError(t, node.handleMessage(ctx, Message{Type: "trigger", SentFrom: leader}))
}

func newGoneLeaderTestNode(ctx context.Context, t *testing.T) *Raft {
	t.Helper()
	node, _ := newLeaderLoopNode(ctx, t)
	node.HandleCustomMessage = func(context.Context, Message) error { return nil }
	node.LeaderMessageTypes = map[MessageType]bool{"trigger": true}
	return node
}

// A leader gone from the topic isn't heard, though its messages still arrive:
// a backlog delivers them late, after the leave, and they must not hold off the
// vote for its successor (#3012). That holds from the leave itself (whenever
// this node saw it), when this node only follows the leader after its leave,
// and on a retry after a split vote seconds later. After a rejoin, or once the
// leader is heard past any backlog (a peer relays it), it is sticky again.
func TestRequestVoteGrantedOnceLeaderLeft(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for name, tc := range map[string]struct {
		leftBeforeFollowed, rejoined bool
		ago                          func(*Raft) time.Duration // since the leave
		granted                      bool
	}{
		"just left":            {ago: func(*Raft) time.Duration { return 0 }, granted: true},
		"left before followed": {leftBeforeFollowed: true, ago: func(*Raft) time.Duration { return 0 }, granted: true},
		"split-vote retry": {ago: func(n *Raft) time.Duration {
			return n.peerLeaveGrace() + n.CooldownPeriod + 2*n.minElectionTimeout()
		}, granted: true},
		"rejoined": {rejoined: true, ago: func(*Raft) time.Duration { return 0 }},
		"relayed": {ago: func(n *Raft) time.Duration {
			return n.departedBacklog() + n.HeartbeatTimeout
		}},
	} {
		t.Run(name, func(t *testing.T) {
			node := newGoneLeaderTestNode(ctx, t)
			leader, candidate := testPeerID(t), testPeerID(t)
			if tc.leftBeforeFollowed {
				leaveOf(t, node, leader, tc.ago(node))
			} else {
				require.NoError(t, node.handleMessage(ctx, heartbeatFrom(t, leader, 3)))
				leaveOf(t, node, leader, tc.ago(node))
			}
			if tc.rejoined {
				id, err := peer.Decode(leader)
				require.NoError(t, err)
				node.markDeparted(id, false)
			}
			lateLeaderMessages(ctx, t, node, leader, 3)
			require.NoError(t, node.handleMessage(ctx, requestVoteFrom(t, candidate, 4)))

			term, votedFor, _ := voteState(node)
			if tc.granted {
				assert.Equal(t, 4, term)
				assert.Equal(t, candidate, votedFor)
			} else {
				assert.Equal(t, 3, term)
				assert.Empty(t, votedFor)
			}
		})
	}
}

// A candidate stays one when a late heartbeat of the leader gone from the
// topic arrives at the lower term (#3012); once that leader is heard past any
// backlog, the candidate follows it again.
func TestCandidateIgnoresGoneLeaderHeartbeat(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for name, relayed := range map[string]bool{"gone": false, "relayed": true} {
		t.Run(name, func(t *testing.T) {
			node := newGoneLeaderTestNode(ctx, t)
			node.CooldownPeriod = 0
			leader := testPeerID(t)
			require.NoError(t, node.handleMessage(ctx, heartbeatFrom(t, leader, 3)))
			ago := time.Duration(0)
			if relayed {
				ago = node.departedBacklog() + node.HeartbeatTimeout
			}
			leaveOf(t, node, leader, ago)
			node.Mutex.Lock()
			node.campaign(ctx, "test")
			node.Mutex.Unlock()
			_, _, role := voteState(node)
			require.Equal(t, Candidate, role)

			require.NoError(t, node.handleMessage(ctx, heartbeatFrom(t, leader, 3)))
			_, _, role = voteState(node)
			if relayed {
				assert.Equal(t, Follower, role)
			} else {
				assert.Equal(t, Candidate, role)
			}
		})
	}
}

// A late heartbeat of a leader gone from the topic doesn't reset the missed
// heartbeats or the election timer, so the timer fallback isn't held off by
// the backlog (#3012).
func TestGoneLeaderHeartbeatHoldsNoTimer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	for name, gone := range map[string]bool{"gone": true, "on topic": false} {
		t.Run(name, func(t *testing.T) {
			node := newGoneLeaderTestNode(ctx, t)
			leader := testPeerID(t)
			require.NoError(t, node.handleMessage(ctx, heartbeatFrom(t, leader, 3)))
			if gone {
				leaveOf(t, node, leader, 0)
			}
			node.Mutex.Lock()
			node.MissedHeartbeats = MaxMissedHeartbeats
			armed := node.timerArmedAt
			node.Mutex.Unlock()

			require.NoError(t, node.handleMessage(ctx, heartbeatFrom(t, leader, 3)))
			node.Mutex.Lock()
			missed, rearmed := node.MissedHeartbeats, node.timerArmedAt != armed
			heard := node.heardLeaderSinceTimerArmed()
			node.Mutex.Unlock()
			if gone {
				assert.Equal(t, MaxMissedHeartbeats, missed)
				assert.False(t, rearmed, "timer re-armed")
				assert.False(t, heard)
			} else {
				assert.Zero(t, missed)
				assert.True(t, rearmed, "timer not re-armed")
			}
		})
	}
}

// A departed peer's late heartbeat at a higher term neither deposes a leader
// nor gets followed (#3012): it led before it left, and its successor's
// heartbeat decides.
func TestGoneLeaderHeartbeatIgnored(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("leader", func(t *testing.T) {
		node := newGoneLeaderTestNode(ctx, t)
		node.CooldownPeriod = 0
		node.Mutex.Lock()
		node.campaign(ctx, "test")
		node.becomeLeader(ctx)
		node.Mutex.Unlock()
		require.Equal(t, Leader, node.GetRole())
		gone := testPeerID(t)
		leaveOf(t, node, gone, 0)
		require.NoError(t, node.handleMessage(ctx, heartbeatFrom(t, gone, node.GetCurrentTerm()+1)))
		assert.Equal(t, Leader, node.GetRole())
	})
	t.Run("follower", func(t *testing.T) {
		node := newGoneLeaderTestNode(ctx, t)
		gone := testPeerID(t)
		leaveOf(t, node, gone, 0)
		require.NoError(t, node.handleMessage(ctx, heartbeatFrom(t, gone, 3)))
		assert.Empty(t, node.GetLeader())
		assert.Zero(t, node.GetCurrentTerm())
	})
}

// A follower whose leader only lost its direct link (a peer still relays it)
// votes for a successor while the leader counts as gone; when that election
// fails and the leader is heard past any backlog, the follower follows it
// again and is sticky: it isn't ignored for as long as the link is down.
func TestRelayedLeaderFollowedAgain(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	node := newGoneLeaderTestNode(ctx, t)
	leader, candidate, other := testPeerID(t), testPeerID(t), testPeerID(t)
	require.NoError(t, node.handleMessage(ctx, heartbeatFrom(t, leader, 3)))
	leaveOf(t, node, leader, 0)
	require.NoError(t, node.handleMessage(ctx, requestVoteFrom(t, candidate, 4)))
	term, votedFor, _ := voteState(node)
	require.Equal(t, 4, term)
	require.Equal(t, candidate, votedFor)

	// the candidate never wins; the leader's heartbeats come relayed
	leaveOf(t, node, leader, node.departedBacklog()+node.HeartbeatTimeout)
	require.NoError(t, node.handleMessage(ctx, heartbeatFrom(t, leader, 3)))
	assert.Equal(t, leader, node.GetLeader())
	assert.False(t, node.isGone(leader))

	require.NoError(t, node.handleMessage(ctx, requestVoteFrom(t, other, 5)))
	term, votedFor, _ = voteState(node)
	assert.Equal(t, 4, term, "vote granted past a relayed leader")
	assert.Equal(t, candidate, votedFor)
}

// A leader that campaigns has lost its role, so hearing it is no reason to refuse.
func TestRequestVoteFromHeardLeaderGranted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	node, _ := newLeaderLoopNode(ctx, t)
	leader := testPeerID(t)
	require.NoError(t, node.handleMessage(ctx, heartbeatFrom(t, leader, 3)))

	require.NoError(t, node.handleMessage(ctx, requestVoteFrom(t, leader, 4)))
	term, votedFor, _ := voteState(node)
	assert.Equal(t, 4, term)
	assert.Equal(t, leader, votedFor)
}

func TestRequestVoteIgnoredByLeader(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	node, _ := newCandidate(ctx, t)
	require.NoError(t, node.handleMessage(ctx, grantedVoteFor(t, node)))
	term := node.GetCurrentTerm()

	require.NoError(t, node.handleMessage(ctx, requestVoteFrom(t, testPeerID(t), term+1)))
	assert.Equal(t, Leader, node.GetRole())
	assert.Equal(t, term, node.GetCurrentTerm())
}

// startCluster runs n fully connected nodes, each first passed to configure, and
// waits until each sees the others on the topic.
func startCluster(ctx context.Context, t *testing.T, n int, configure ...func(*Raft)) []*Raft {
	t.Helper()
	nodes := newCluster(ctx, t, n, configure...)
	for _, node := range nodes {
		go node.Run(ctx)
	}
	waitForSubscribed(t, nodes, n)
	return nodes
}

// newCluster builds n fully connected nodes, each first passed to configure,
// without running them.
func newCluster(ctx context.Context, t *testing.T, n int, configure ...func(*Raft)) []*Raft {
	t.Helper()
	nodes := make([]*Raft, 0, n)
	for i := 0; i < n; i++ {
		h, err := libp2psetup.NewHost(ctx)
		require.NoError(t, err)
		t.Cleanup(func() { _ = h.Close() })
		ps, err := libp2psetup.MakePubsub(ctx, h)
		require.NoError(t, err)
		for _, other := range nodes {
			require.NoError(t, h.Connect(ctx, peer.AddrInfo{ID: other.Host.ID(), Addrs: other.Host.Addrs()}))
		}
		topic, err := ps.Join(topicString)
		require.NoError(t, err)

		node := NewRaftNode(h, ps, topic, 100, time.Second)
		node.LeaderJob = func(context.Context) error { return nil }
		node.HandleCustomMessage = func(context.Context, Message) error { return nil }
		for _, c := range configure {
			c(node)
		}
		nodes = append(nodes, node)
	}
	return nodes
}

// waitForSubscribed waits until each of the nodes sees n-1 peers on the topic.
func waitForSubscribed(t *testing.T, nodes []*Raft, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, node := range nodes {
			if node.SubscribersCount() != n-1 {
				return false
			}
		}
		return true
	}, testElectionWait, 50*time.Millisecond, "peers not subscribed")
}

// singleLeader returns the leader when exactly one node leads and every other
// node follows it. A follower can be at a higher term than its leader, when it
// campaigned while the leader was heard.
func singleLeader(nodes []*Raft) (*Raft, bool) {
	var leader *Raft
	for _, node := range nodes {
		if node.GetRole() == Leader {
			if leader != nil {
				return nil, false
			}
			leader = node
		}
	}
	if leader == nil {
		return nil, false
	}
	id := leader.GetHostId()
	for _, node := range nodes {
		if node == leader {
			continue
		}
		if node.GetRole() != Follower || node.GetLeader() != id {
			return nil, false
		}
	}
	return leader, true
}

func waitForSingleLeader(t *testing.T, nodes []*Raft, msg string) *Raft {
	t.Helper()
	var leader *Raft
	require.Eventually(t, func() bool {
		var ok bool
		leader, ok = singleLeader(nodes)
		return ok
	}, testElectionWait, 50*time.Millisecond, msg)
	return leader
}

func forceNextElection(node *Raft) {
	node.Mutex.Lock()
	defer node.Mutex.Unlock()
	node.MissedHeartbeats = MaxMissedHeartbeats
	node.CooldownPeriod = 0
}

func otherNode(nodes []*Raft, node *Raft) *Raft {
	for _, n := range nodes {
		if n != node {
			return n
		}
	}
	return nil
}

func TestLoneCandidateWins(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nodes := startCluster(ctx, t, 1)
	waitForSingleLeader(t, nodes, "lone node did not elect itself")
}

// The flap seen on the two mainnet nodes: a follower that stalls past its
// election timeout must not win on its own vote while its peer still leads.
func TestStalledFollowerDoesNotDeposeLeader(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nodes := startCluster(ctx, t, 2)
	leader := waitForSingleLeader(t, nodes, "no initial leader")
	follower := otherNode(nodes, leader)
	term := leader.GetCurrentTerm()

	forceNextElection(follower)
	follower.startElection(ctx)
	require.Greater(t, follower.GetCurrentTerm(), term, "no election started")

	deadline := time.Now().Add(10 * leader.minElectionTimeout())
	for time.Now().Before(deadline) {
		require.Equal(t, Leader, leader.GetRole(), "leader deposed")
		require.Equal(t, term, leader.GetCurrentTerm(), "leader adopted the candidate's term")
		require.NotEqual(t, Leader, follower.GetRole(), "candidate won without its peer's vote")
		time.Sleep(testLeaderInterval)
	}
	// back to following, at its higher term
	assert.Equal(t, Follower, follower.GetRole())
	assert.Equal(t, leader.GetHostId(), follower.GetLeader())
}

func TestSurvivorTakesOverWhenLeaderDies(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nodes := startCluster(ctx, t, 2)
	leader := waitForSingleLeader(t, nodes, "no initial leader")
	survivor := otherNode(nodes, leader)

	start := time.Now()
	require.NoError(t, leader.Host.Close())
	waitForSingleLeader(t, []*Raft{survivor}, "survivor did not take over")
	t.Logf("survivor led after %s", time.Since(start))
}

// A leader that is still connected but no longer heard is replaced by the peers
// that form a majority without it.
func TestSilentLeaderReplacedByMajority(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nodes := startCluster(ctx, t, 3)
	leader := waitForSingleLeader(t, nodes, "no initial leader")
	others := []*Raft{}
	for _, node := range nodes {
		if node != leader {
			others = append(others, node)
		}
	}

	// sendHeartbeat takes the mutex, so holding it silences the leader
	leader.Mutex.Lock()
	var unlock sync.Once
	release := func() { unlock.Do(leader.Mutex.Unlock) }
	defer release()

	waitForSingleLeader(t, others, "no leader elected without the silent one")
	release()
	newLeader := waitForSingleLeader(t, nodes, "old leader did not rejoin")
	assert.NotEqual(t, leader.GetHostId(), newLeader.GetHostId())
}

func TestSimultaneousCandidatesConverge(t *testing.T) {
	for _, n := range []int{2, 3} {
		t.Run(fmt.Sprintf("%d nodes", n), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			nodes := startCluster(ctx, t, n)
			leader := waitForSingleLeader(t, nodes, "no initial leader")
			term := leader.GetCurrentTerm()

			leader.Mutex.Lock()
			leader.ResignLeader()
			leader.Mutex.Unlock()

			// every node campaigns at once, at the same term
			start := make(chan struct{})
			var wg sync.WaitGroup
			for _, node := range nodes {
				forceNextElection(node)
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					node.startElection(ctx)
				}()
			}
			close(start)
			wg.Wait()

			newLeader := waitForSingleLeader(t, nodes, "candidates did not converge")
			assert.Greater(t, newLeader.GetCurrentTerm(), term)
		})
	}
}

func liveCount(node *Raft) int {
	_, live := node.voterCounts()
	return live
}

func TestLiveVotersSkipsSilentPeer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nodes := startCluster(ctx, t, 2)
	node, peerID := nodes[0], nodes[1].Host.ID()
	setSeen := func(ago time.Duration) {
		stamp, _ := node.peerSeen.LoadOrStore(peerID, &atomic.Int64{})
		stamp.(*atomic.Int64).Store(int64(time.Since(leaderClockEpoch) - ago))
	}

	node.Mutex.Lock()
	defer node.Mutex.Unlock()
	setSeen(node.PeerSilenceTimeout / 2) // a stall below the timeout
	assert.Equal(t, 1, liveCount(node))
	setSeen(node.PeerSilenceTimeout + time.Second)
	assert.Equal(t, 0, liveCount(node))

	// a subscribed peer not heard from yet counts from now
	node.peerSeen.Delete(peerID)
	assert.Equal(t, 1, liveCount(node))
	_, ok := node.peerSeen.Load(peerID)
	assert.True(t, ok)

	// one that left the topic is forgotten once long silent, not before
	gone, flapping := peer.ID("gone"), peer.ID("flapping")
	old := &atomic.Int64{}
	old.Store(int64(time.Since(leaderClockEpoch) - 7*node.PeerSilenceTimeout))
	node.peerSeen.Store(gone, old)
	recent := &atomic.Int64{}
	recent.Store(int64(time.Since(leaderClockEpoch)))
	node.peerSeen.Store(flapping, recent)
	assert.Equal(t, 1, liveCount(node))
	_, ok = node.peerSeen.Load(gone)
	assert.False(t, ok)
	_, ok = node.peerSeen.Load(flapping)
	assert.True(t, ok)
}

// Two grants of one peer, e.g. for the terms of two candidacies, are one vote.
func TestPeerVoteCountsOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nodes := newCluster(ctx, t, 4) // 3 votes needed
	for _, node := range nodes {
		sub, err := node.Topic.Subscribe()
		require.NoError(t, err)
		defer sub.Cancel()
	}
	waitForSubscribed(t, nodes, 4)
	node := nodes[0]
	forceNextElection(node)
	node.startElection(ctx)
	require.Equal(t, Candidate, node.GetRole())

	for i := 0; i < 3; i++ {
		// a new SentFrom each time: the signer counts
		require.NoError(t, node.handleFrom(ctx, grantedVoteFor(t, node), nodes[1].GetHostId()))
	}
	assert.Equal(t, Candidate, node.GetRole(), "won on one peer's vote")

	for _, voter := range []*Raft{node, nodes[2]} {
		require.NoError(t, node.handleFrom(ctx, grantedVoteFor(t, node), voter.GetHostId()))
	}
	assert.Equal(t, Leader, node.GetRole(), "three voters are a majority of four")
}

// A new candidacy starts without the votes of the last one.
func TestVotesResetPerCandidacy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	node, _ := newCandidate(ctx, t)
	node.Mutex.Lock()
	defer node.Mutex.Unlock()
	node.VotesReceived[testPeerID(t)] = true
	term := node.Term

	node.campaign(ctx, "test")
	require.Equal(t, term+1, node.Term, "no new candidacy")
	assert.Empty(t, node.VotesReceived)
}

// A win that relies on counting a silent peer out waits for the grace: a peer
// heard again within it counts again and stops the win; one still silent doesn't.
func TestSilentPeerWinWaitsForGrace(t *testing.T) {
	for name, heardAgain := range map[string]bool{"still silent": false, "heard again": true} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			nodes := startCluster(ctx, t, 2)
			leader := waitForSingleLeader(t, nodes, "no initial leader")
			node := otherNode(nodes, leader)
			// silences the leader, so nothing but this test moves the stamp
			leader.Mutex.Lock()
			defer leader.Mutex.Unlock()

			setPeerSeen := func(ago time.Duration) {
				stamp, _ := node.peerSeen.Load(leader.Host.ID())
				stamp.(*atomic.Int64).Store(int64(time.Since(leaderClockEpoch) - ago))
			}
			node.Mutex.Lock()
			node.Role, node.Term, node.VotesReceived = Candidate, node.Term+5, map[string]bool{}
			setPeerSeen(node.PeerSilenceTimeout + time.Second)
			node.Mutex.Unlock()

			require.NoError(t, node.handleMessage(ctx, grantedVoteFor(t, node)))
			assert.Equal(t, Candidate, node.GetRole(), "won before the grace")
			if heardAgain {
				setPeerSeen(0)
			}

			time.Sleep(node.minElectionTimeout() + testLoopSettle)
			if heardAgain {
				assert.Equal(t, Candidate, node.GetRole(), "won though the peer was heard")
			} else {
				assert.Equal(t, Leader, node.GetRole(), "didn't win once the grace passed")
			}
		})
	}
}

func TestLeaderJobWatchdogAtLeastThreeJobIntervals(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	node, jobs := newLeaderLoopNode(ctx, t)
	node.LeaderJobWatchdog = testLeaderInterval // below the job interval
	node.LeaderJobTimeout = 4 * testLeaderInterval

	node.Mutex.Lock()
	node.becomeLeader(ctx)
	node.Mutex.Unlock()

	require.Eventually(t, func() bool { return jobs.Load() >= 3 }, 5*time.Second, testLeaderInterval)
	assert.Equal(t, Leader, node.GetRole(), "resigned between healthy jobs")
}

// A leader that hangs but stays connected (subscribed, sends nothing) is replaced
// on 2 nodes once it has been silent for PeerSilenceTimeout.
func TestHungConnectedLeaderReplaced(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const silence = 2 * time.Second
	nodes := startCluster(ctx, t, 2, func(r *Raft) { r.PeerSilenceTimeout = silence })
	leader := waitForSingleLeader(t, nodes, "no initial leader")
	survivor := otherNode(nodes, leader)

	// sendHeartbeat takes the mutex, and the test LeaderJob publishes nothing
	leader.Mutex.Lock()
	var unlock sync.Once
	release := func() { unlock.Do(leader.Mutex.Unlock) }
	defer release()

	start := time.Now()
	require.Eventually(t, func() bool { return survivor.GetRole() == Leader }, testElectionWait, 50*time.Millisecond, "survivor did not take over")
	took := time.Since(start)
	t.Logf("survivor led after %s", took)
	// its last heartbeat came at most an interval before the lock
	assert.GreaterOrEqual(t, took, silence-2*survivor.HeartbeatTimeout, "won before the peer counted as silent")

	release()
	newLeader := waitForSingleLeader(t, nodes, "hung leader did not rejoin")
	assert.Equal(t, survivor, newLeader)
}

// Heartbeats alive, rounds dead: the leader resigns after LeaderJobWatchdog and
// its peer takes over, not the resigned node again.
func TestStuckLeaderJobResigns(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const watchdog = time.Second
	failing := map[*Raft]*atomic.Bool{}
	nodes := startCluster(ctx, t, 2, func(r *Raft) {
		r.LeaderJobWatchdog = watchdog
		r.LeaderJobTimeout = 100 * time.Millisecond
		fail := &atomic.Bool{}
		failing[r] = fail
		r.LeaderJob = func(context.Context) error {
			if fail.Load() {
				return fmt.Errorf("stuck")
			}
			return nil
		}
	})
	leader := waitForSingleLeader(t, nodes, "no initial leader")
	peer := otherNode(nodes, leader)
	term := leader.GetCurrentTerm()

	// healthy jobs keep it leading past the watchdog
	time.Sleep(2 * watchdog)
	require.Equal(t, Leader, leader.GetRole())
	require.Equal(t, term, leader.GetCurrentTerm())

	failing[leader].Store(true)
	require.Eventually(t, func() bool { return leader.GetRole() != Leader }, 3*watchdog, 20*time.Millisecond, "stuck leader did not resign")

	newLeader := waitForSingleLeader(t, nodes, "peer did not take over")
	assert.Equal(t, peer, newLeader, "resigned node won its term back")
}

func TestResignedStuckLeaderHoldsOffCampaign(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// a live peer, so the resign goes ahead
	nodes := startCluster(ctx, t, 2)
	node := waitForSingleLeader(t, nodes, "no initial leader")
	node.Mutex.Lock()
	resign := node.Resign
	node.Mutex.Unlock()

	require.True(t, node.resignStuckLeader(resign, node.LeaderJobWatchdog))
	require.NotEqual(t, Leader, node.GetRole())

	forceNextElection(node)
	electionsBefore := electionsStarted(t, metrics.RaftElectionReasonTimeout)
	node.startElection(ctx)
	assert.NotEqual(t, Candidate, node.GetRole())
	assert.Equal(t, electionsBefore, electionsStarted(t, metrics.RaftElectionReasonTimeout))
}

// Resigning helps only if a peer can take over: a lone leader whose jobs fail
// keeps its term and keeps retrying.
func TestLoneStuckLeaderKeepsLeading(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	node, jobs := newLeaderLoopNode(ctx, t)
	node.LeaderJob = func(context.Context) error {
		jobs.Add(1)
		return fmt.Errorf("stuck")
	}
	node.LeaderJobWatchdog = 3 * testLeaderInterval

	node.Mutex.Lock()
	node.becomeLeader(ctx)
	term := node.Term
	node.Mutex.Unlock()

	time.Sleep(5 * node.LeaderJobWatchdog)
	assert.Equal(t, Leader, node.GetRole())
	assert.Equal(t, term, node.GetCurrentTerm())
	before := jobs.Load()
	time.Sleep(testLoopSettle)
	assert.Greater(t, jobs.Load(), before, "leader loop stopped")
}

// A follower that refuses for stickiness still answers, so the candidate hears
// it and can't count it out as silent.
func TestStickyRefusalReplies(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	node, _ := newLeaderLoopNode(ctx, t)
	sub, err := node.Topic.Subscribe()
	require.NoError(t, err)
	defer sub.Cancel()

	leader, candidate := testPeerID(t), testPeerID(t)
	require.NoError(t, node.handleMessage(ctx, heartbeatFrom(t, leader, 3)))
	require.NoError(t, node.handleMessage(ctx, requestVoteFrom(t, candidate, 4)))

	raw, err := sub.Next(ctx)
	require.NoError(t, err)
	msg, err := node.unmarshalMessage(raw.Data)
	require.NoError(t, err)
	require.Equal(t, ReplyVote, msg.Type)
	var reply ReplyRequestVoteMessage
	require.NoError(t, decodeInner(msg.Data, &reply))
	assert.False(t, reply.VoteGranted)
	assert.Equal(t, candidate, reply.LeaderID)
}
