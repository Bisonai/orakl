package raft

import (
	"context"
	"errors"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/metrics"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
)

const HEARTBEAT_TIMEOUT = 100 * time.Millisecond

// forgedLogSampler limits the warnings about forged messages, over all feeds.
var forgedLogSampler = &zerolog.BurstSampler{Burst: 5, Period: time.Minute}

// leaderClockEpoch gives leaderClock monotonic timestamps that fit in an atomic.
var leaderClockEpoch = time.Now()

func NewRaftNode(
	h host.Host,
	ps *pubsub.PubSub,
	topic *pubsub.Topic,
	messageBuffer int,
	leaderJobTimeout time.Duration,
) *Raft {
	r := &Raft{
		Host:  h,
		Ps:    ps,
		Topic: topic,

		Role:          "follower",
		VotedFor:      "",
		LeaderID:      "",
		VotesReceived: map[string]bool{},
		Term:          0,
		Mutex:         sync.Mutex{},

		MessageBuffer:    make(chan *pubsub.Message, messageBuffer),
		Resign:           make(chan interface{}),
		HeartbeatTimeout: HEARTBEAT_TIMEOUT,

		LeaderJobTimeout: leaderJobTimeout,
		MissedHeartbeats: 0,
		CooldownPeriod:   DefaultCooldownPeriod,
		LastElectionTime: time.Time{},

		PeerSilenceTimeout: DefaultPeerSilenceTimeout,
		LeaderJobWatchdog:  DefaultLeaderJobWatchdog,

		SparseHeartbeat: SparseHeartbeatEnabled(),
	}
	return r
}

// Run blocks until ctx is done and the topic subscription is released. The
// topic itself stays open: its owner closes it, so a stopped node can Run again.
func (r *Raft) Run(ctx context.Context) {
	subDone := make(chan struct{})
	go func() {
		defer close(subDone)
		r.subscribe(ctx)
	}()
	defer func() { <-subDone }()
	if r.peerLeaveGrace() >= 0 {
		if events, err := r.Topic.EventHandler(); err != nil {
			log.Warn().Err(err).Str("Player", "Raft").Msg("no topic peer events, not electing on a leader leaving")
		} else {
			leavesDone := make(chan struct{})
			go func() {
				defer close(leavesDone)
				r.watchPeerLeaves(ctx, events)
			}()
			defer func() { <-leavesDone }()
		}
	}
	// a stopped node can't lead: without resigning, a restart keeps the Leader
	// role with no leader loop, so it never campaigns and refuses votes. Run
	// returns once the leader loop and its jobs have, so a stopped node
	// publishes no further round (becomeLeader refuses once ctx is done).
	defer func() {
		r.Mutex.Lock()
		if r.Role == Leader {
			r.ResignLeader()
		}
		r.Mutex.Unlock()
		r.waitLeaderLoops()
	}()
	r.Mutex.Lock()
	r.startElectionTimer()
	r.Mutex.Unlock()
	for {
		select {
		case rawMsg := <-r.MessageBuffer:
			// the signed author, not the payload's SentFrom
			r.stampPeer(rawMsg.GetFrom())
			go func(*pubsub.Message) {
				msg, err := r.unmarshalMessage(rawMsg.Data)
				if err != nil {
					log.Error().Err(err).Msg("failed to unmarshal message")
					return
				}

				err = r.handleFrom(ctx, msg, rawMsg.GetFrom().String())
				if err != nil {
					if errors.Is(err, errorSentinel.ErrAggregatorNonLeaderRaftMessage) {
						log.Debug().Err(err).Str("Player", "Raft").Msg("failed to handle message")
					} else {
						log.Error().Err(err).Str("Player", "Raft").Msg("failed to handle message")
					}
				}
			}(rawMsg)
		case <-r.ElectionTimer.C:
			r.startElection(ctx)
		case <-ctx.Done():
			return
		}
	}
}

func (r *Raft) subscribe(ctx context.Context) {
	sub, err := r.Topic.Subscribe()
	if err != nil {
		log.Error().Err(err).Msg("failed to subscribe to topic")
		return
	}
	// cancel only: closing the topic here made a restarted node unusable (#2783)
	defer sub.Cancel()
	for {
		select {
		case <-ctx.Done():
			log.Debug().Msg("context cancelled")
			return
		default:
			rawMsg, err := sub.Next(ctx)
			if err != nil {
				if ctx.Err() != nil {
					// stop or refresh, not a topic failure (#2985)
					log.Debug().Err(err).Msg("topic subscription stopped")
					return
				}
				log.Error().Err(err).Msg("failed to get message from topic")
				continue
			}
			select {
			case r.MessageBuffer <- rawMsg:
			case <-ctx.Done():
				return
			}
		}
	}
}

// handler for incoming messages

// handleMessage handles a message whose payload SentFrom is taken as its author.
func (r *Raft) handleMessage(ctx context.Context, msg Message) error {
	return r.handleFrom(ctx, msg, msg.SentFrom)
}

// handleFrom handles a message published by author, the signed pubsub author.
// Only a message whose SentFrom is its author counts as the leader being heard
// (silence metrics, stickiness, liveness): another peer can't keep a leader
// alive by naming it (#2782). A custom message whose SentFrom isn't its author is
// dropped: its handler trusts SentFrom (#2870).
func (r *Raft) handleFrom(ctx context.Context, msg Message, author string) error {
	authentic := msg.SentFrom == author
	// heartbeats record in handleHeartbeat, once validated
	if msg.Type != Heartbeat && authentic {
		if r.LeaderMessageTypes[msg.Type] {
			r.reviveIfHeard(author)
		}
		r.recordLeaderSilence(author, r.LeaderMessageTypes[msg.Type])
		r.stampWantHeartbeats(msg.Type, author)
	}
	switch msg.Type {
	case Heartbeat:
		return r.handleHeartbeat(msg, authentic)
	case RequestVote:
		return r.handleRequestVote(ctx, msg)
	case ReplyVote:
		return r.handleReplyVote(ctx, msg, author)
	default:
		if !authentic {
			metrics.RecordP2PRejected(metrics.P2PRejectedReasonAuthor)
			logger := log.Sample(forgedLogSampler)
			logger.Warn().Str("Player", "Raft").Str("Topic", r.Topic.String()).Str("Type", string(msg.Type)).Str("Sender", msg.SentFrom).Str("Author", author).Msg("dropping message not signed by its sender")
			return nil
		}
		return r.HandleCustomMessage(ctx, msg)
	}
}

func (r *Raft) handleHeartbeat(msg Message, authentic bool) error {
	if msg.SentFrom == r.GetHostId() {
		return nil
	}
	var heartbeatMessage HeartbeatMessage
	err := decodeInner(msg.Data, &heartbeatMessage)
	if err != nil {
		log.Error().Err(err).Msg("failed to unmarshal heartbeat message")
		return err
	}

	if heartbeatMessage.LeaderID != msg.SentFrom {
		return errorSentinel.ErrRaftLeaderIdMismatch
	}

	// a departed leader's late heartbeat is no leader: it doesn't hold off the
	// election timer, end a candidacy, depose a leader or get followed, nor
	// stamp its clock (#3012)
	if authentic {
		r.reviveIfHeard(msg.SentFrom)
	}
	if r.isGone(heartbeatMessage.LeaderID) {
		return nil
	}

	// after validating: an invalid heartbeat must not split a real gap in two
	if authentic {
		r.recordLeaderSilence(msg.SentFrom, true)
		r.stampWantHeartbeats(Heartbeat, msg.SentFrom)
	}

	r.Mutex.Lock()
	defer r.Mutex.Unlock()

	r.MissedHeartbeats = 0

	currentRole := r.Role
	currentTerm := r.Term

	// A node that campaigned past a live leader its peers still hear stays at the
	// higher term: the leader and those peers ignore its RequestVote. Without a
	// live leader of its own it follows this one, or it would ignore the leader's
	// heartbeats and keep campaigning against it for as long as it leads. A
	// leader at a higher term than the one it hears takes over, or a stale one
	// heard first would hold it off.
	followLower := heartbeatMessage.Term < currentTerm && currentRole != Leader &&
		(!r.hearsLeaderOtherThan(heartbeatMessage.LeaderID) ||
			heartbeatMessage.Term > r.leaderClock.Load().term)

	// ends a candidacy, or a late granted vote would still make this node leader
	if r.Role == Candidate && (heartbeatMessage.Term >= currentTerm || followLower) {
		r.setRole(Follower)
	}

	if r.Role == Follower {
		r.startElectionTimer()
	}

	if heartbeatMessage.Term > currentTerm {
		if currentRole == Leader {
			r.ResignLeader()
		}
		r.Term = heartbeatMessage.Term
		r.followLeader(heartbeatMessage.LeaderID, heartbeatMessage.Term)

		return nil
	} else if heartbeatMessage.Term == currentTerm {
		if currentRole == Leader {
			if r.GetHostId() < heartbeatMessage.LeaderID {
				r.ResignLeader()
				r.followLeader(heartbeatMessage.LeaderID, heartbeatMessage.Term)
			} else {
				return nil
			}
		} else {
			r.followLeader(heartbeatMessage.LeaderID, heartbeatMessage.Term)
		}
	} else if followLower {
		// it gave up campaigning, so its own vote at this term is void and
		// mustn't deny a candidate at this term once the leader is gone
		if r.VotedFor == r.GetHostId() {
			r.VotedFor = ""
		}
		r.followLeader(heartbeatMessage.LeaderID, heartbeatMessage.Term)
	}

	return nil
}

func (r *Raft) handleRequestVote(ctx context.Context, msg Message) error {
	reply, granted, err := r.decideVote(msg)
	if err != nil || !reply {
		return err
	}
	// without Mutex: a slow publish must not hold up heartbeats (#2749). The
	// vote is already recorded, so another candidate handled meanwhile is denied
	// at this term. A grant that goes out late is like one the network delays.
	return r.sendReplyVote(ctx, msg.SentFrom, granted)
}

// decideVote handles a RequestVote except for its reply: it records a granted
// vote, and reports whether to reply and with what.
func (r *Raft) decideVote(msg Message) (reply, granted bool, err error) {
	r.Mutex.Lock()
	defer r.Mutex.Unlock()
	// leader stickiness: neither a leader nor a node that still hears one grants
	// a vote or adopts the candidate's term, so a node that stalled briefly can't
	// depose a leader its peers hear. A follower still denies, so the candidate
	// hears from it and doesn't count it out as silent (liveVoters).
	if r.Role == Leader {
		return false, false, nil
	}
	if r.hearsLeaderOtherThan(msg.SentFrom) {
		return true, false, nil
	}

	var requestVoteMessage RequestVoteMessage
	if err := decodeInner(msg.Data, &requestVoteMessage); err != nil {
		log.Error().Err(err).Msg("failed to unmarshal request vote message")
		return false, false, err
	}

	if requestVoteMessage.Term < r.Term {
		return true, false, nil
	}

	if requestVoteMessage.Term > r.Term {
		r.Term = requestVoteMessage.Term
		r.setRole(Follower)
		r.VotedFor = ""
	}

	if r.Role == Candidate && requestVoteMessage.Term == r.Term && msg.SentFrom != r.GetHostId() {
		r.setRole(Follower)
		return true, false, nil
	}

	if r.VotedFor != "" && r.VotedFor != msg.SentFrom {
		return true, false, nil
	}

	r.VotedFor = msg.SentFrom
	r.votedAt = time.Now()
	r.startElectionTimer()
	log.Debug().Bool("vote granted", true).Msg("voted")
	return true, true, nil
}

// handleReplyVote counts a vote author granted this candidate, once per
// candidacy: replies carry no term, so author's grants for two of them can both
// arrive in the later one.
func (r *Raft) handleReplyVote(ctx context.Context, msg Message, author string) error {
	r.Mutex.Lock()
	defer r.Mutex.Unlock()
	if r.Role != Candidate {
		return nil
	}

	var replyVoteMessage ReplyRequestVoteMessage
	err := decodeInner(msg.Data, &replyVoteMessage)
	if err != nil {
		return err
	}

	if replyVoteMessage.LeaderID != r.GetHostId() {
		return nil
	}

	if replyVoteMessage.VoteGranted && replyVoteMessage.LeaderID == r.GetHostId() && r.Role == Candidate {
		r.VotesReceived[author] = true
		log.Debug().Int("vote received", len(r.VotesReceived)).Msg("vote received")
		subscribed, live := r.voterCounts()
		if len(r.VotesReceived) >= votesNeeded(subscribed) {
			r.becomeLeader(ctx)
		} else if len(r.VotesReceived) >= votesNeeded(live) {
			r.recountAfterGrace(ctx)
		}
	}
	return nil
}

// hearsLeaderOtherThan reports whether a heartbeat or LeaderMessageTypes message
// from the current leader arrived within the minimum election timeout, and that
// leader isn't candidate. A leader campaigning has lost its role, and a node
// always votes for itself. Rounds' leader messages count, not only heartbeats,
// so this still holds once heartbeats are sent less often (#2747). Messages any
// node sends (votes, price data, proofs) don't: a deposed leader still sends
// them. A leader that goes quiet turns this false before any peer can time out;
// one whose jobs stop resigns (LeaderJobWatchdog), so it can't hold off an
// election that is needed for long. A leader gone from the topic (isGone)
// isn't heard, whatever of its messages is still being handled (#3012).
func (r *Raft) hearsLeaderOtherThan(candidate string) bool {
	if candidate == r.GetHostId() {
		return false
	}
	clock := r.leaderClock.Load()
	if clock == nil || clock.id == candidate {
		return false
	}
	if r.isGone(clock.id) {
		return false
	}
	return since(&clock.activeAt) < r.minElectionTimeout()
}

// stampPeer records a message from a peer, for liveVoters. Runs for every
// received message, so lock-free and allocating only for a new peer.
func (r *Raft) stampPeer(id peer.ID) {
	if id == r.Host.ID() {
		return
	}
	now := int64(time.Since(leaderClockEpoch))
	if stamp, ok := r.peerSeen.Load(id); ok {
		storeLater(stamp.(*atomic.Int64), now)
		return
	}
	fresh := &atomic.Int64{}
	fresh.Store(now)
	if stamp, loaded := r.peerSeen.LoadOrStore(id, fresh); loaded {
		storeLater(stamp.(*atomic.Int64), now)
	}
}

// voterCounts returns the peers subscribed to the topic, and those of them that
// sent any message within PeerSilenceTimeout. A peer that hangs while still connected then stops
// counting, so a lone candidate wins on its own vote after the timeout instead
// of waiting for the connection to drop. A peer not heard from yet counts from
// when it's first seen subscribed. One that left is forgotten only once long
// silent too, so a hung peer whose connection flaps can't renew its grace. The
// caller holds Mutex.
func (r *Raft) voterCounts() (subscribed, live int) {
	timeout := r.PeerSilenceTimeout
	if timeout <= 0 {
		timeout = DefaultPeerSilenceTimeout // zero would count every peer out
	}
	listed := r.Ps.ListPeers(r.Topic.String())
	listedSet := make(map[peer.ID]bool, len(listed))
	for _, id := range listed {
		listedSet[id] = true
		stamp, ok := r.peerSeen.Load(id)
		if !ok {
			r.stampPeer(id)
			live++
			continue
		}
		if since(stamp.(*atomic.Int64)) < timeout {
			live++
		}
	}
	r.peerSeen.Range(func(id, stamp any) bool {
		if !listedSet[id.(peer.ID)] && since(stamp.(*atomic.Int64)) > 6*timeout {
			r.peerSeen.Delete(id)
		}
		return true
	})
	return len(listed), live
}

// recountAfterGrace wins the election a minimum election timeout from now if
// the votes are then still enough, counting only live voters. A win that relies
// on counting a silent peer out waits this long: followers only talk during
// rounds, so a healthy peer can look silent until it answers this election, and
// two candidates that each count the other out would both lead. A peer that's
// alive answers within the grace and counts again. The caller holds Mutex.
func (r *Raft) recountAfterGrace(ctx context.Context) {
	if r.recountTerm == r.Term {
		return
	}
	term := r.Term
	r.recountTerm = term
	time.AfterFunc(r.minElectionTimeout(), func() {
		r.Mutex.Lock()
		defer r.Mutex.Unlock()
		if ctx.Err() != nil || r.Role != Candidate || r.Term != term {
			return
		}
		if _, live := r.voterCounts(); len(r.VotesReceived) >= votesNeeded(live) {
			r.becomeLeader(ctx)
		}
	})
}

// votesNeeded is a strict majority of the voters: the live peers on this node's
// topic (liveVoters) plus the node itself, whose own vote is counted. A lone node wins
// on its own vote, so it keeps serving while every peer is gone; with any peer it
// needs that peer's grant too.
func votesNeeded(peers int) int {
	return (peers+1)/2 + 1
}

// publishing messages

func (r *Raft) PublishMessage(ctx context.Context, msg Message) error {
	msg.Timestamp = time.Now()
	data, err := encodeMessage(msg)
	if err != nil {
		return err
	}
	if err = r.Topic.Publish(ctx, data); err != nil {
		return err
	}
	metrics.RecordP2PPublished(string(msg.Type), len(data))
	r.stampLeaderMessageSent(msg.Type, msg.Timestamp)
	return nil
}

// sendHeartbeat publishes for the leader loop that owns resign, unless that loop
// has lost its term. The check is under Mutex, where resign gets closed: a loop
// parked here during a resign would otherwise publish the term just adopted from
// the new leader.
func (r *Raft) sendHeartbeat(ctx context.Context, resign <-chan interface{}) error {
	r.Mutex.Lock()
	if resigned(resign) {
		r.Mutex.Unlock()
		return nil
	}
	heartbeatMessage := HeartbeatMessage{
		LeaderID: r.GetHostId(),
		Term:     r.Term,
	}
	r.Mutex.Unlock()
	marshalledHeartbeatMsg, err := encodeInner(heartbeatMessage)
	if err != nil {
		log.Error().Err(err).Msg("failed to marshal heartbeat message")
		return err
	}

	message := Message{
		Type:     Heartbeat,
		SentFrom: r.GetHostId(),
		Data:     marshalledHeartbeatMsg,
	}
	err = r.PublishMessage(ctx, message)
	if err != nil {
		log.Error().Err(err).Msg("failed to send heartbeat")
		return err
	}
	return nil
}

func (r *Raft) sendReplyVote(ctx context.Context, to string, voteGranted bool) error {
	replyVoteMessage := ReplyRequestVoteMessage{
		VoteGranted: voteGranted,
		LeaderID:    to,
	}
	marshalledReplyVoteMsg, err := encodeInner(replyVoteMessage)
	if err != nil {
		return err
	}
	message := Message{
		Type:     ReplyVote,
		SentFrom: r.GetHostId(),
		Data:     marshalledReplyVoteMsg,
	}
	err = r.PublishMessage(ctx, message)
	if err != nil {
		return err
	}
	return nil
}

func (r *Raft) sendRequestVote(ctx context.Context, term int) error {
	requestVoteMessage := RequestVoteMessage{
		Term: term,
	}
	marshalledRequestVoteMsg, err := encodeInner(requestVoteMessage)
	if err != nil {
		return err
	}

	message := Message{
		Type:     RequestVote,
		SentFrom: r.GetHostId(),
		Data:     marshalledRequestVoteMsg,
	}
	err = r.PublishMessage(ctx, message)
	if err != nil {
		return err
	}
	return nil
}

// utility functions

func resigned(resign <-chan interface{}) bool {
	select {
	case <-resign:
		return true
	default:
		return false
	}
}

func (r *Raft) ResignLeader() {
	if r.Resign != nil {
		close(r.Resign)
		r.Resign = nil
		r.cancelLeaderTerm()
		r.setRole(Follower)
		r.LeaderID = ""
		r.leaderClock.Store(nil)
		r.startElectionTimer()
	}
}

// cancelLeaderTerm cancels the leader jobs of the current term, if any. The
// caller holds Mutex.
func (r *Raft) cancelLeaderTerm() {
	if r.cancelTerm != nil {
		r.cancelTerm()
		r.cancelTerm = nil
	}
}

// followLeader sets another peer as the current leader at the term it leads in,
// and restarts the silence clock from now only if it changed. The term can be
// below this node's own (see handleHeartbeat). The caller holds Mutex.
func (r *Raft) followLeader(leaderID string, term int) {
	// a later election without a leader holds an unhealthy node off again
	r.unhealthyCampaignAfter = time.Time{}
	if r.LeaderID == leaderID {
		if clock := r.leaderClock.Load(); clock != nil {
			clock.term = term // re-elected
		}
		return
	}
	r.LeaderID = leaderID
	now := int64(time.Since(leaderClockEpoch))
	clock := &leaderClock{id: leaderID, term: term, followedAt: now}
	clock.lastSeen.Store(now)
	clock.activeAt.Store(now)
	r.recordLeaderChangeSilence(r.leaderClock.Swap(clock), term)
	r.notifyLeaderChange()
}

// notifyLeaderChange wakes AwaitLeader. The caller holds Mutex.
func (r *Raft) notifyLeaderChange() {
	if r.leaderFollowed != nil {
		close(r.leaderFollowed)
		r.leaderFollowed = nil
	}
}

// AwaitLeader reports whether this node follows leaderID, waiting up to the
// minimum election timeout for it to (or until ctx is done). A new leader
// publishes its first heartbeat and then its first leader job's message (a
// round trigger) right away, but a follower handles messages concurrently and
// pubsub validates them out of order, so the trigger can be handled before
// the heartbeat that makes its sender the leader (#2999). It doesn't wait
// while this node leads or still hears another leader: a new leader got its
// votes from nodes that hear none (leader stickiness), and a deposed or
// split-brain leader's message stays rejected at once, as before.
func (r *Raft) AwaitLeader(ctx context.Context, leaderID string) bool {
	timer := time.NewTimer(r.minElectionTimeout())
	defer timer.Stop()
	for {
		r.Mutex.Lock()
		if r.LeaderID == leaderID {
			r.Mutex.Unlock()
			return true
		}
		if r.Role == Leader || r.hearsLeaderOtherThan(leaderID) {
			r.Mutex.Unlock()
			return false
		}
		if r.leaderFollowed == nil {
			r.leaderFollowed = make(chan struct{})
		}
		followed := r.leaderFollowed
		r.Mutex.Unlock()

		select {
		case <-followed:
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// recordLeaderChangeSilence observes how long the outgoing leader had been silent
// when it was replaced, which recordLeaderSilence can't see: no further message
// matches its clock. old is nil when there was no leader to replace. Two live
// leaders at one term flip LeaderID on each heartbeat, which isn't a failover, so
// it's skipped. Same term alone isn't enough, as terms aren't unique across nodes:
// a real failover also shows silence past the missed heartbeats and minimum election
// timers that detecting it takes (see getRandomElectionTimeout, startElection).
// term is the new leader's. The caller holds Mutex.
func (r *Raft) recordLeaderChangeSilence(old *leaderClock, term int) {
	if old == nil {
		return
	}
	gap := since(&old.lastSeen)
	if old.term == term && gap < (MaxMissedHeartbeats+1)*5*r.HeartbeatTimeout {
		return
	}
	metrics.RecordRaftLeaderChangeSilence(gap)
}

// recordLeaderSilence observes the gap since the previous message from the
// current leader. The message that makes a leader runs before its clock exists,
// so it records nothing and no gap spans two leaders. Own messages never match:
// the clock is nil while this node leads, and otherwise holds another peer. Runs
// for every received message, so lock-free and no allocation. A message other
// than a vote also stamps activeAt, for leader stickiness.
func (r *Raft) recordLeaderSilence(sentFrom string, active bool) {
	clock := r.leaderClock.Load()
	if clock == nil || clock.id != sentFrom {
		return
	}
	now := int64(time.Since(leaderClockEpoch))
	if active {
		storeLater(&clock.activeAt, now)
	}
	// an older message landing last would make the next gap too long
	if prev, moved := storeLater(&clock.lastSeen, now); moved {
		metrics.RecordRaftLeaderSilence(time.Duration(now - prev))
	}
}

// storeLater moves stamp forward to now, and returns the value it replaced.
// Handlers run concurrently, so an older message landing last must not move it
// back: then it reports false.
func storeLater(stamp *atomic.Int64, now int64) (prev int64, moved bool) {
	for {
		prev = stamp.Load()
		if now <= prev {
			return prev, false
		}
		if stamp.CompareAndSwap(prev, now) {
			return prev, true
		}
	}
}

// since returns the time elapsed from a leaderClock timestamp.
func since(stamp *atomic.Int64) time.Duration {
	// load first: the stamp can't then be ahead of now
	at := stamp.Load()
	return time.Since(leaderClockEpoch) - time.Duration(at)
}

func (r *Raft) setLeaderState() {
	// a loop from an earlier term that never resigned must not outlive this one
	if r.Resign != nil {
		close(r.Resign)
	}
	r.cancelLeaderTerm()
	r.Resign = make(chan interface{})
	r.ElectionTimer.Stop()
	r.Term++
	r.setRole(Leader)
	r.LeaderID = r.GetHostId()
	r.recordLeaderChangeSilence(r.leaderClock.Swap(nil), r.Term)
	r.notifyLeaderChange()
}

// becomeLeader takes the role and starts the leader loop, unless ctx is done:
// Run has returned or is returning, and a vote reply still being handled must
// not make a stopped node lead. The caller holds Mutex.
func (r *Raft) becomeLeader(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	r.setLeaderState()
	termCtx, cancelTerm := context.WithCancel(ctx) // cancelled on resign, for the jobs
	r.cancelTerm = cancelTerm

	// captured before the goroutine starts: ResignLeader nils r.Resign and a
	// later term replaces it, so the loop only uses its own
	resign := r.Resign
	heartbeatTicker := time.NewTicker(r.HeartbeatTimeout)
	leaderJobTicker := time.NewTicker(r.LeaderJobTimeout)
	// a job interval near the watchdog would trip it between healthy jobs
	watchdog := max(r.LeaderJobWatchdog, 3*r.LeaderJobTimeout)
	if r.LeaderJobWatchdog <= 0 {
		watchdog = max(DefaultLeaderJobWatchdog, 3*r.LeaderJobTimeout)
	}
	// last successful job of this term, from when it began
	jobDone := &atomic.Int64{}
	jobDone.Store(int64(time.Since(leaderClockEpoch)))
	runJob := func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error().Msgf("recovered from panic in LeaderJob: %v", r)
			}
		}()
		if termCtx.Err() != nil {
			return
		}
		if err := r.LeaderJob(termCtx); err != nil {
			if termCtx.Err() == nil {
				log.Error().Err(err).Msg("failed to execute leader job")
			}
			return
		}
		storeLater(jobDone, int64(time.Since(leaderClockEpoch)))
	}

	// Jobs run one at a time on their own goroutine, so a slow one delays no
	// heartbeat and can't pile up more; one tick that comes meanwhile is kept
	// and runs right after it. The loop hands the ticks over: once it stalls,
	// triggers stop with the heartbeats, and peers elect.
	jobTicks := make(chan struct{}, 1)
	requestJob := func() {
		select {
		case jobTicks <- struct{}{}:
		default:
		}
	}
	r.leaderLoops.add()
	go func() {
		defer r.leaderLoops.done()
		for {
			select {
			case <-termCtx.Done():
				return
			case <-jobTicks:
				runJob()
			}
		}
	}()

	r.leaderLoops.add()
	go func() {
		defer r.leaderLoops.done()
		defer func() {
			if p := recover(); p != nil {
				log.Error().Msgf("recovered from panic in leader loop: %v", p)
				r.resignBrokenLoop(resign)
			}
		}()
		defer heartbeatTicker.Stop()
		defer leaderJobTicker.Stop()

		// this term's last published heartbeat, for skipHeartbeat; only this
		// goroutine uses it, so an earlier term's loop can't move it
		heartbeatAt := int64(neverSent)
		beat := func() {
			at := int64(time.Since(leaderClockEpoch))
			if err := r.sendHeartbeat(ctx, resign); err != nil {
				log.Error().Err(err).Msg("failed to send heartbeat")
				return
			}
			heartbeatAt = at
			r.stampLeaderSent(at)
		}

		beat()
		if resigned(resign) {
			return
		}
		requestJob()

		for {
			// select below picks at random, so a tick queued during the last
			// iteration could otherwise run after a resign
			if resigned(resign) {
				return
			}

			select {
			case <-resign:
				return

			case <-heartbeatTicker.C:
				if since(jobDone) > watchdog {
					if r.resignStuckLeader(resign, watchdog) {
						return
					}
					// no peer to take over: check again a watchdog from now
					storeLater(jobDone, int64(time.Since(leaderClockEpoch)))
				}
				if r.resignUnhealthyLeader(resign) {
					return
				}
				if r.skipHeartbeat(heartbeatAt) {
					metrics.RecordRaftHeartbeatSkipped()
					continue
				}
				beat()

			case <-leaderJobTicker.C:
				requestJob()

			case <-ctx.Done():
				log.Debug().Msg("context cancelled")
				return
			}
		}
	}()
}

// leaderLoopStopWait bounds how long a stopping Run waits for the leader loop,
// its jobs and a vote request being sent, so one stuck in a publish can't hold a
// stop forever.
const leaderLoopStopWait = 5 * time.Second

// waitLeaderLoops waits for every goroutine counted in leaderLoops to return,
// up to leaderLoopStopWait. Called without Mutex: they take it.
func (r *Raft) waitLeaderLoops() {
	select {
	case <-r.leaderLoops.idleChan():
	case <-time.After(leaderLoopStopWait):
		log.Warn().Str("Player", "Raft").Dur("waited", leaderLoopStopWait).Msg("leader job or vote request still running after stop")
	}
}

func (r *Raft) minElectionTimeout() time.Duration {
	return r.HeartbeatTimeout * 5
}

// resignStuckLeader gives up a term whose leader jobs stopped succeeding, while
// its heartbeats would keep peers following it: rounds stop but no election
// happens (e.g. trigger publishes failing). A stall on Mutex stops the
// heartbeats and jobs too, so peers time out and count it out (liveVoters)
// instead.
//
// It stops the heartbeats, and holds off campaigning for twice the longest a
// peer takes to notice and campaign, so a peer takes over rather than this node
// winning the term back. With no live peer to take over it keeps the term, as
// resigning would only add an outage. Reports whether the loop must stop.
func (r *Raft) resignStuckLeader(resign <-chan interface{}, watchdog time.Duration) bool {
	r.Mutex.Lock()
	defer r.Mutex.Unlock()
	if resigned(resign) {
		return true
	}
	if _, live := r.voterCounts(); live == 0 {
		return false
	}
	log.Warn().Str("Player", "Raft").Dur("watchdog", watchdog).Msg("no leader job succeeded, resigning")
	r.ResignLeader()
	r.MissedHeartbeats = 0
	r.campaignAfter = time.Now().Add(2 * r.maxElectionDetection())
	return true
}

// resignBrokenLoop gives up the term of a leader loop that panicked: nothing
// sends its heartbeats and rounds anymore, but the node would still take itself
// for the leader and refuse votes (#2758). It leaves the election to a live
// peer like resignStuckLeader; a lone node campaigns again as usual.
func (r *Raft) resignBrokenLoop(resign <-chan interface{}) {
	r.Mutex.Lock()
	defer r.Mutex.Unlock()
	if resigned(resign) {
		return
	}
	log.Warn().Str("Player", "Raft").Msg("leader loop stopped, resigning")
	r.ResignLeader()
	r.MissedHeartbeats = 0
	if _, live := r.voterCounts(); live > 0 {
		r.campaignAfter = time.Now().Add(2 * r.maxElectionDetection())
	}
}

// maxElectionDetection is the longest a follower takes from a leader's last
// heartbeat to campaigning: every missed heartbeat plus the one that starts the
// election, each up to the maximum election timeout.
func (r *Raft) maxElectionDetection() time.Duration {
	return (MaxMissedHeartbeats + 1) * 2 * r.minElectionTimeout()
}

// heardLeaderSinceTimerArmed reports whether a LeaderMessageTypes message (or a
// heartbeat) from the current leader arrived after the election timer was last
// armed. It reads the leader's lock-free activeAt stamp, so the message path
// takes no Mutex for it (#2749). Leader messages carry no term: only the leader
// this node follows counts, and they never change who that is, which only a
// heartbeat (with its term) or an election does. A deposed leader's late
// trigger therefore counts only on a follower that hasn't heard of its
// successor yet, and holds off its election by at most one timer period, as a
// late heartbeat would. A leader gone from the topic (isGone) isn't heard.
// The caller holds Mutex.
func (r *Raft) heardLeaderSinceTimerArmed() bool {
	clock := r.leaderClock.Load()
	if clock == nil || r.isGone(clock.id) {
		return false
	}
	// the heartbeat that made it the leader already reset the timer
	active := clock.activeAt.Load()
	return active > r.timerArmedAt && active > clock.followedAt
}

func (r *Raft) getRandomElectionTimeout() time.Duration {
	baseTimeout := r.minElectionTimeout()
	jitter := time.Duration(rand.Int63n(int64(r.minElectionTimeout())))
	return baseTimeout + jitter
}

// startElectionTimer (re)arms the election timer. The caller holds Mutex, or
// nothing else runs yet.
func (r *Raft) startElectionTimer() {
	r.timerArmedAt = int64(time.Since(leaderClockEpoch))
	if r.ElectionTimer != nil {
		if !r.ElectionTimer.Stop() {
			select {
			case <-r.ElectionTimer.C:
				log.Debug().Msg("Old timer channel drained")
			default:
				log.Debug().Msg("Old timer channel already empty")
			}
		}
		r.ElectionTimer.Reset(r.getRandomElectionTimeout())
	} else {
		r.ElectionTimer = time.NewTimer(r.getRandomElectionTimeout())
	}
}

func (r *Raft) startElection(ctx context.Context) {
	r.Mutex.Lock()
	defer r.Mutex.Unlock()

	// the timer can fire just as a winning vote is handled, so this runs on the
	// new leader. Stays disarmed: ResignLeader, the only way out of the role,
	// restarts it.
	if r.Role == Leader {
		return
	}

	// a trigger or price fix from the leader since the timer was armed counts
	// as a heartbeat, so a leader busy with rounds isn't timed out
	if r.Role == Follower && r.heardLeaderSinceTimerArmed() {
		r.MissedHeartbeats = 0
		r.startElectionTimer()
		return
	}

	if r.MissedHeartbeats < MaxMissedHeartbeats {
		r.MissedHeartbeats++
		log.Debug().Int("missed heartbeats", r.MissedHeartbeats).Msg("missed heartbeats")
		r.startElectionTimer()
		return
	}

	r.campaign(ctx, metrics.RaftElectionReasonTimeout)
}

// campaign starts an election for reason, unless a stuck term's hold-off or the
// cooldown is active: then the timer retries it, with no missed heartbeats left
// to count. The caller holds Mutex.
func (r *Raft) campaign(ctx context.Context, reason string) {
	// a stopping node must not bump its term and solicit votes
	if ctx.Err() != nil {
		return
	}
	if time.Now().Before(r.campaignAfter) {
		log.Debug().Msg("resigned a stuck term, skipping election.")
		r.MissedHeartbeats = MaxMissedHeartbeats
		r.startElectionTimer()
		return
	}

	if r.holdOffUnhealthyCampaign() {
		log.Debug().Msg("unhealthy, leaving the election to a peer.")
		r.MissedHeartbeats = MaxMissedHeartbeats
		r.startElectionTimer()
		return
	}

	if !r.LastElectionTime.IsZero() && time.Since(r.LastElectionTime) < r.CooldownPeriod {
		log.Debug().Msg("Election cooldown period active, skipping election.")
		r.MissedHeartbeats = MaxMissedHeartbeats
		r.startElectionTimer()
		return
	}

	log.Debug().Str("reason", reason).Msg("start election")
	metrics.RecordRaftElectionStarted(reason)
	r.Term++
	r.VotesReceived = map[string]bool{}
	r.setRole(Candidate)
	r.VotedFor = r.GetHostId()
	r.MissedHeartbeats = 0

	r.LastElectionTime = time.Now()

	r.startElectionTimer()

	// off this goroutine: a slow publish must hold up neither Mutex nor Run,
	// which hands out the peers' messages (#2749)
	term := r.Term
	r.leaderLoops.add()
	go func() {
		defer r.leaderLoops.done()
		// the candidacy may have ended before this runs
		r.Mutex.Lock()
		current := r.Role == Candidate && r.Term == term
		r.Mutex.Unlock()
		if ctx.Err() != nil || !current {
			return
		}
		if err := r.sendRequestVote(ctx, term); err != nil {
			log.Error().Err(err).Msg("failed to send request vote")
		}
	}()
}

func (r *Raft) unmarshalMessage(data []byte) (Message, error) {
	return decodeMessage(data)
}

// goroutineCount counts running goroutines, with a channel closed whenever the
// count is zero. Unlike a WaitGroup it can be added to while a wait that timed
// out is abandoned, so a stop that gave up can't break a later Run. The zero
// value is ready.
type goroutineCount struct {
	mu   sync.Mutex
	n    int
	idle chan struct{} // closed while n is 0; nil until the first add
}

func (c *goroutineCount) add() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == 0 {
		c.idle = make(chan struct{})
	}
	c.n++
}

func (c *goroutineCount) done() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n--
	if c.n == 0 {
		close(c.idle)
	}
}

// idleChan returns a channel that is closed once the count is zero.
func (c *goroutineCount) idleChan() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == 0 {
		closed := make(chan struct{})
		close(closed)
		return closed
	}
	return c.idle
}
