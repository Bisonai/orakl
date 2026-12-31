package raft

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testLeaderInterval = 20 * time.Millisecond
	testLoopSettle     = 5 * testLeaderInterval
)

// newLeaderLoopNode returns a node that counts leader job runs and has the short
// tickers these tests wait on.
func newLeaderLoopNode(ctx context.Context, t *testing.T) (*Raft, *atomic.Int64) {
	t.Helper()
	node := newPublishTestNode(ctx, t)
	node.HeartbeatTimeout = testLeaderInterval
	node.LeaderJobTimeout = testLeaderInterval
	node.startElectionTimer()

	jobs := &atomic.Int64{}
	node.LeaderJob = func(context.Context) error {
		jobs.Add(1)
		return nil
	}
	return node, jobs
}

// assertLoopStopped checks that no leader job starts anymore. Only a running
// loop starts them, so its ticker must be stopped.
func assertLoopStopped(t *testing.T, jobs *atomic.Int64) {
	t.Helper()
	time.Sleep(testLoopSettle)
	before := jobs.Load()
	time.Sleep(testLoopSettle)
	assert.Equal(t, before, jobs.Load(), "leader loop still running")
}

func TestLeaderLoopStopsOnResignDuringFirstJob(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	node, jobs := newLeaderLoopNode(ctx, t)
	started := make(chan struct{})
	release := make(chan struct{})
	countJob := node.LeaderJob
	var first atomic.Bool
	node.LeaderJob = func(ctx context.Context) error {
		if first.CompareAndSwap(false, true) {
			close(started)
			<-release
		}
		return countJob(ctx)
	}

	node.Mutex.Lock()
	node.becomeLeader(ctx)
	node.Mutex.Unlock()

	<-started
	node.Mutex.Lock()
	node.ResignLeader()
	node.Mutex.Unlock()
	close(release)

	assertLoopStopped(t, jobs)
}

func TestLeaderLoopStopsOnResignMidIteration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	node, jobs := newLeaderLoopNode(ctx, t)

	node.Mutex.Lock()
	node.becomeLeader(ctx)
	node.Mutex.Unlock()

	require.Eventually(t, func() bool { return jobs.Load() >= 2 }, 5*time.Second, testLeaderInterval, "loop not running")

	// sendHeartbeat takes the mutex, so holding it past a tick parks the loop
	// inside its heartbeat branch, where it can't be selecting on the channel
	node.Mutex.Lock()
	time.Sleep(testLoopSettle)
	node.ResignLeader()
	node.Mutex.Unlock()

	assertLoopStopped(t, jobs)
	assert.Equal(t, Follower, node.GetRole())
}

func TestLeaderLoopStartsNoJobAfterResign(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	node, jobs := newLeaderLoopNode(ctx, t)

	// a queued tick loses to the resign only by chance without the priority
	// check, so one round wouldn't catch it
	for round := 0; round < 10; round++ {
		start := jobs.Load()
		node.Mutex.Lock()
		node.becomeLeader(ctx)
		node.Mutex.Unlock()
		require.Eventually(t, func() bool { return jobs.Load() >= start+2 }, 5*time.Second, testLeaderInterval, "loop not running")

		// parks the loop in its heartbeat branch while the job ticker queues
		node.Mutex.Lock()
		time.Sleep(testLoopSettle)
		before := jobs.Load()
		node.ResignLeader()
		node.Mutex.Unlock()

		time.Sleep(testLoopSettle)
		assert.Equal(t, before, jobs.Load(), "round %d", round)
	}
}

func TestLeaderLoopExitDoesNotStopReelectedLoop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	node, jobs := newLeaderLoopNode(ctx, t)

	node.Mutex.Lock()
	node.becomeLeader(ctx)
	node.Mutex.Unlock()

	// parks the first loop's goroutine on the mutex, so it can only see the
	// resign after the next term has started its loop
	node.Mutex.Lock()
	time.Sleep(testLoopSettle)
	node.ResignLeader()
	node.becomeLeader(ctx)
	node.Mutex.Unlock()

	time.Sleep(testLoopSettle)
	before := jobs.Load()
	require.Eventually(t, func() bool { return jobs.Load() > before }, 5*time.Second, testLeaderInterval,
		"new term's loop stopped running jobs after the old loop exited")

	node.Mutex.Lock()
	node.ResignLeader()
	node.Mutex.Unlock()

	assertLoopStopped(t, jobs)
}

func TestLeaderLoopFromEarlierTermStopsOnNewTerm(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	node, jobs := newLeaderLoopNode(ctx, t)

	node.Mutex.Lock()
	node.becomeLeader(ctx)
	firstResign := node.Resign
	node.becomeLeader(ctx) // no resign in between
	node.Mutex.Unlock()

	select {
	case <-firstResign:
	case <-time.After(5 * time.Second):
		t.Fatal("earlier term's loop was not told to stop")
	}

	node.Mutex.Lock()
	node.ResignLeader()
	node.Mutex.Unlock()

	assertLoopStopped(t, jobs)
}

// lead makes node the leader and resigns it when the test ends.
func lead(ctx context.Context, t *testing.T, node *Raft) {
	t.Helper()
	node.Mutex.Lock()
	defer node.Mutex.Unlock()
	node.becomeLeader(ctx)
	t.Cleanup(func() {
		node.Mutex.Lock()
		defer node.Mutex.Unlock()
		node.ResignLeader()
	})
}

// A panic in the first job costs that round only (#2758).
func TestLeaderLoopSurvivesPanicInFirstJob(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	node, jobs := newLeaderLoopNode(ctx, t)
	heartbeats := countHeartbeats(ctx, t, node)
	countJob := node.LeaderJob
	var first atomic.Bool
	node.LeaderJob = func(ctx context.Context) error {
		if first.CompareAndSwap(false, true) {
			panic("first job")
		}
		return countJob(ctx)
	}
	lead(ctx, t, node)

	require.Eventually(t, func() bool { return jobs.Load() >= 2 && heartbeats.Load() >= 3 }, 5*time.Second, testLeaderInterval, "silent leader")
	assert.Equal(t, Leader, node.GetRole())
}

// A panic in the loop itself gives up the role, so the node can't lead without
// a loop: it would send nothing and refuse votes.
func TestLeaderLoopPanicResigns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	node, jobs := newLeaderLoopNode(ctx, t)
	node.CanLead = func() bool { panic("in the loop") }
	lead(ctx, t, node)

	require.Eventually(t, func() bool { return node.GetRole() == Follower }, 5*time.Second, testLeaderInterval, "leads without a loop")
	assertLoopStopped(t, jobs)

	// it can lead again
	node.CanLead = nil
	lead(ctx, t, node)
	before := jobs.Load()
	require.Eventually(t, func() bool { return jobs.Load() > before }, 5*time.Second, testLeaderInterval, "loop not running")
}

func TestSlowFirstJobDoesNotDelayHeartbeats(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	node, _ := newLeaderLoopNode(ctx, t)
	heartbeats := countHeartbeats(ctx, t, node)
	release := make(chan struct{})
	defer close(release)
	node.LeaderJob = func(context.Context) error {
		<-release
		return nil
	}
	lead(ctx, t, node)

	require.Eventually(t, func() bool { return heartbeats.Load() >= 3 }, 5*time.Second, testLeaderInterval, "heartbeats wait for the first job")
}

func TestResignCancelsRunningJob(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	node, _ := newLeaderLoopNode(ctx, t)
	running, cancelled := make(chan struct{}, 1), make(chan struct{}, 1)
	node.LeaderJob = func(ctx context.Context) error {
		running <- struct{}{}
		<-ctx.Done()
		cancelled <- struct{}{}
		return ctx.Err()
	}
	lead(ctx, t, node)
	receive(t, running, "no job started")

	node.Mutex.Lock()
	node.ResignLeader()
	node.Mutex.Unlock()
	receive(t, cancelled, "job still running after resign")
}

// Jobs don't pile up behind a slow one, and rounds go on after it.
func TestSlowJobHoldsBackFurtherJobs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	node, jobs := newLeaderLoopNode(ctx, t)
	heartbeats := countHeartbeats(ctx, t, node)
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var started atomic.Int64
	countJob := node.LeaderJob
	node.LeaderJob = func(ctx context.Context) error {
		// not the first one, which ran on the loop's own goroutine before #2758
		if started.Add(1) > 1 {
			<-release
		}
		return countJob(ctx)
	}
	lead(ctx, t, node)

	require.Eventually(t, func() bool { return started.Load() >= 2 }, 5*time.Second, testLeaderInterval, "no second job")
	// as many job ticks go by, at the same interval
	seen := heartbeats.Load()
	require.Eventually(t, func() bool { return heartbeats.Load() >= seen+10 }, 5*time.Second, testLeaderInterval, "no heartbeats")
	assert.Equal(t, int64(2), started.Load(), "jobs running at once")

	releaseOnce.Do(func() { close(release) })
	require.Eventually(t, func() bool { return jobs.Load() >= 5 }, 5*time.Second, testLeaderInterval, "no jobs after the slow one")
}

// A loop stalled on Mutex starts no jobs either: their triggers would keep
// peers following a leader whose rounds can't complete.
func TestStalledLeaderLoopStartsNoJobs(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	node, jobs := newLeaderLoopNode(ctx, t)
	lead(ctx, t, node)
	require.Eventually(t, func() bool { return jobs.Load() >= 2 }, 5*time.Second, testLeaderInterval, "loop not running")

	node.Mutex.Lock()
	defer node.Mutex.Unlock()
	assertLoopStopped(t, jobs)
}
