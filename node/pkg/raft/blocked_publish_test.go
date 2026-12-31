package raft

import (
	"context"
	"sync"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blockPublishes makes node's publishes of msgType block until the test ends or
// release is called, and hands each such message to entered first.
func blockPublishes(t *testing.T, node *Raft, msgType MessageType) (entered <-chan Message, release func()) {
	t.Helper()
	in := make(chan Message, 16)
	released := make(chan struct{})
	// a topic validator runs inside Topic.Publish
	require.NoError(t, node.Ps.RegisterTopicValidator(topicString, func(_ context.Context, _ peer.ID, raw *pubsub.Message) bool {
		if msg, err := node.unmarshalMessage(raw.Data); err == nil && msg.Type == msgType {
			in <- msg
			<-released
		}
		return true
	}))
	var once sync.Once
	release = func() { once.Do(func() { close(released) }) }
	t.Cleanup(release)
	return in, release
}

func receive[T any](t *testing.T, ch <-chan T, msg string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal(msg)
		panic("unreachable")
	}
}

// A vote reply stuck in its publish holds up no heartbeat (#2749), and the vote
// already counts: another candidate at that term is denied.
func TestBlockedVoteReplyDoesNotHoldMutex(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	node, _ := newLeaderLoopNode(ctx, t)
	entered, _ := blockPublishes(t, node, ReplyVote)
	first, second, leader := testPeerID(t), testPeerID(t), testPeerID(t)

	reply := func() ReplyRequestVoteMessage {
		var r ReplyRequestVoteMessage
		require.NoError(t, decodeInner(receive(t, entered, "no vote reply published").Data, &r))
		return r
	}
	go func() { _ = node.handleMessage(ctx, requestVoteFrom(t, first, 5)) }()
	assert.Equal(t, ReplyRequestVoteMessage{VoteGranted: true, LeaderID: first}, reply())
	go func() { _ = node.handleMessage(ctx, requestVoteFrom(t, second, 5)) }()
	assert.Equal(t, ReplyRequestVoteMessage{VoteGranted: false, LeaderID: second}, reply(), "voted twice in a term")

	heard := make(chan error, 1)
	go func() { heard <- node.handleMessage(ctx, heartbeatFrom(t, leader, 6)) }()
	require.NoError(t, receive(t, heard, "heartbeat blocked by a vote reply's publish"))
	assert.Equal(t, leader, node.GetLeader())
}

// A RequestVote stuck in its publish holds up neither Mutex nor Run, which has
// to keep handing out the peers' messages.
func TestBlockedRequestVoteDoesNotBlockRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	node, _ := newLeaderLoopNode(ctx, t)
	entered, release := blockPublishes(t, node, RequestVote)
	node.MissedHeartbeats = MaxMissedHeartbeats
	done := make(chan struct{})
	go func() {
		defer close(done)
		node.Run(ctx)
	}()
	defer func() {
		cancel()
		release()
		<-done
	}()
	receive(t, entered, "no election started")

	leader := testPeerID(t)
	id, err := peer.Decode(leader)
	require.NoError(t, err)
	data, err := encodeMessage(heartbeatFrom(t, leader, 9))
	require.NoError(t, err)
	node.MessageBuffer <- &pubsub.Message{Message: &pb.Message{From: []byte(id), Data: data}}

	// not GetLeader: it would hang on a held Mutex
	require.Eventually(t, func() bool {
		clock := node.leaderClock.Load()
		return clock != nil && clock.id == leader
	}, 5*time.Second, testLeaderInterval, "heartbeat blocked by a RequestVote's publish")
}

// No vote is requested for a candidacy that ended before the request's check. One
// already handed to the publish still goes out.
func TestNoRequestVoteAfterCandidacyEnds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for name, tc := range map[string]struct {
		end      func(*Raft)
		requests int
	}{
		"still candidate": {func(*Raft) {}, 1},
		"follower":        {func(r *Raft) { r.setRole(Follower) }, 0},
		"later term":      {func(r *Raft) { r.Term++ }, 0},
	} {
		t.Run(name, func(t *testing.T) {
			node, _ := newLeaderLoopNode(ctx, t)
			published, release := blockPublishes(t, node, RequestVote)
			release() // only records them

			node.Mutex.Lock()
			node.campaign(ctx, "timeout")
			// for a request that doesn't wait for Mutex to go out
			time.Sleep(testLoopSettle)
			tc.end(node)
			node.Mutex.Unlock()

			receive(t, node.leaderLoops.idleChan(), "vote request still running")
			assert.Len(t, published, tc.requests)
		})
	}
}
