package noncemanagerv2

import (
	"context"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/kaiachain/kaia/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hangingClient's PendingNonceAt answers nonce once release is closed.
type hangingClient struct {
	*fakeClient
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	timeout time.Duration // left when called, 0 without a deadline
}

func (c *hangingClient) PendingNonceAt(ctx context.Context, a common.Address) (uint64, error) {
	if deadline, ok := ctx.Deadline(); ok {
		c.timeout = time.Until(deadline)
	}
	c.once.Do(func() { close(c.entered) })
	select {
	case <-c.release:
		return c.fakeClient.PendingNonceAt(ctx, a)
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// hangingReset starts a Reset whose lookup hangs until answer is called with
// the nonce to answer; answer returns once Reset is done.
func hangingReset(t *testing.T, m *NonceManagerV2, base *fakeClient) (c *hangingClient, answer func(uint64)) {
	t.Helper()
	c = &hangingClient{fakeClient: base, entered: make(chan struct{}), release: make(chan struct{})}
	m.client = c
	done := make(chan error, 1)
	go func() { done <- m.Reset(context.Background()) }()
	<-c.entered
	return c, func(n uint64) {
		base.setNonce(n)
		close(c.release)
		require.NoError(t, <-done)
	}
}

// A hanging nonce lookup during Reset holds up neither Acquire nor Release.
func TestAcquireNotBlockedByReset(t *testing.T) {
	m, base := newTestManager(t, 100)
	c, answer := hangingReset(t, m, base)

	const hang = 2 * time.Second
	start := time.Now()
	done := make(chan time.Duration, 1)
	go func() {
		m.Release(m.Acquire())
		done <- time.Since(start)
	}()
	var took time.Duration
	select {
	case took = <-done:
		answer(100)
	case <-time.After(hang):
		answer(100)
		took = <-done
	}
	assert.Less(t, took, hang/2, "Acquire waited for the lookup of Reset")
	assert.Greater(t, c.timeout, time.Duration(0), "lookup without timeout")
}

// The pool leaves out the nonces of leases open during the lookup, and only
// those.
func TestResetKeepsOpenLeases(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pending uint64 // answered after 100-104 were taken and ended before, 105-107 taken during the lookup
		release int    // index of the lease released after the Reset, -1: none
		want    []uint64
	}{
		{"earlier nonces lost", 102, -1, []uint64{102, 103, 104, 108, 109}},
		{"earlier nonces lost, one released", 102, 1, []uint64{102, 103, 104, 106, 108, 109}},
		{"nothing lost", 105, -1, []uint64{108, 109}},
		{"some sent before the answer", 106, -1, []uint64{108, 109}},
		{"used nonce not released", 106, 0, []uint64{108, 109}},
		{"pool behind the chain", 120, 0, []uint64{120, 121}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, base := newTestManager(t, 100)
			for range 5 {
				m.End(m.Acquire())
			}
			_, answer := hangingReset(t, m, base)
			var during []*Lease
			for i := range 3 {
				during = append(during, m.Acquire())
				require.Equal(t, uint64(105+i), during[i].Nonce)
			}
			m.End(during[2]) // the node may have answered before its tx
			answer(tc.pending)
			if tc.release >= 0 {
				m.Release(during[tc.release])
			}

			var got []uint64
			for range tc.want {
				got = append(got, m.Acquire().Nonce)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// The pool starts far below the open leases: it still skips them when it gets
// there, over a refill.
func TestResetFarBelowOpenLeases(t *testing.T) {
	m, base := newTestManager(t, 300)
	kept, released := m.Acquire(), m.Acquire()
	base.setNonce(2)
	require.NoError(t, m.Reset(context.Background()))

	for want := uint64(2); want < 300; want++ {
		require.Equal(t, want, m.Acquire().Nonce)
	}
	assert.Equal(t, uint64(302), m.Acquire().Nonce)
	m.Release(released) // the pool is past it
	assert.Equal(t, uint64(301), m.Acquire().Nonce)
	assert.Equal(t, uint64(300), kept.Nonce)
}

// A gap is healed once the lease of the lost tx has ended, or its holder hangs
// for longer than leaseMax. Nonces of others waiting behind it stay taken.
func TestResetHealsGap(t *testing.T) {
	for name, end := range map[string]func(*NonceManagerV2, *Lease){
		"ended": (*NonceManagerV2).End,
		"hangs": func(_ *NonceManagerV2, l *Lease) { l.at = l.at.Add(-leaseMax - time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			m, _ := newTestManager(t, 100)
			lost, waiting := m.Acquire(), m.Acquire()
			require.NoError(t, m.Reset(context.Background()))
			end(m, lost)
			require.NoError(t, m.Reset(context.Background()))

			assert.Equal(t, uint64(101), waiting.Nonce)
			assert.Equal(t, uint64(100), m.Acquire().Nonce)
			assert.Equal(t, uint64(102), m.Acquire().Nonce)
			assert.Len(t, m.open, 3)
		})
	}
}

// Two Resets at once: the older answer must not bring back a nonce used since.
func TestOverlappingResets(t *testing.T) {
	m, base := newTestManager(t, 100)
	c := &staleClient{fakeClient: base, entered: make(chan struct{}), release: make(chan struct{})}
	m.client = c
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- m.Reset(context.Background()) }()
	<-c.entered
	go func() { second <- m.Reset(context.Background()) }()
	select {
	case err := <-second: // not serialized
		second <- err
	case <-time.After(50 * time.Millisecond):
	}
	mined := m.Acquire()
	base.setNonce(101)
	m.End(mined)
	close(c.release)
	require.NoError(t, <-first)
	require.NoError(t, <-second)

	assert.Equal(t, uint64(100), mined.Nonce)
	assert.Equal(t, uint64(101), m.Acquire().Nonce)
}

// staleClient's first answer is the nonce when asked, given once release is
// closed.
type staleClient struct {
	*fakeClient
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (c *staleClient) PendingNonceAt(ctx context.Context, a common.Address) (uint64, error) {
	nonce, err := c.fakeClient.PendingNonceAt(ctx, a)
	c.once.Do(func() {
		close(c.entered)
		<-c.release
	})
	return nonce, err
}

// Released during the lookup: back in the pool, once.
func TestResetReleasedMeanwhile(t *testing.T) {
	m, base := newTestManager(t, 100)
	_, answer := hangingReset(t, m, base)
	a, b := m.Acquire(), m.Acquire()
	m.Release(a)
	answer(100)
	m.Release(a)

	assert.Equal(t, uint64(101), b.Nonce)
	assert.Equal(t, uint64(100), m.Acquire().Nonce)
	assert.Equal(t, uint64(102), m.Acquire().Nonce)
}

// A failed lookup changes nothing.
func TestResetLookupFails(t *testing.T) {
	m, base := newTestManager(t, 100)
	before := m.Acquire()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.client = &hangingClient{fakeClient: base, entered: make(chan struct{}), release: make(chan struct{})}
	require.ErrorIs(t, m.Reset(ctx), context.Canceled)

	m.Release(before)
	assert.Equal(t, uint64(100), m.Acquire().Nonce)
	assert.Equal(t, uint64(101), m.Acquire().Nonce)
}

// fakeChain accepts each nonce once and answers the lowest not accepted, with
// a delay before and after it looks.
type fakeChain struct {
	*fakeClient
	mu       sync.Mutex
	accepted map[uint64]bool
	twice    []uint64
	next     uint64
}

func (c *fakeChain) PendingNonceAt(context.Context, common.Address) (uint64, error) {
	jitter()
	c.mu.Lock()
	next := c.next
	c.mu.Unlock()
	jitter()
	return next, nil
}

func (c *fakeChain) send(nonce uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.accepted[nonce] {
		c.twice = append(c.twice, nonce)
	}
	c.accepted[nonce] = true
	for c.accepted[c.next] {
		c.next++
	}
}

func (c *fakeChain) mined(nonce uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return nonce < c.next
}

func jitter() { time.Sleep(time.Duration(rand.IntN(200)) * time.Microsecond) }

// Submissions that fail before sending, get lost or are mined, with Resets at
// any time: no nonce is sent twice, and every gap closes (a sent tx waits
// until all before it are sent).
func TestConcurrentReset(t *testing.T) {
	m, _ := newTestManager(t, 0)
	chain := &fakeChain{accepted: map[uint64]bool{}}
	m.client = chain
	ctx := context.Background()
	deadline := time.Now().Add(20 * time.Second)
	submit := func(outcome int) {
		l := m.Acquire()
		defer m.End(l)
		jitter()
		switch outcome {
		case 0: // not sent
			m.Release(l)
		case 1: // lost: noticed, then Reset
			m.End(l)
			assert.NoError(t, m.Reset(ctx))
		default:
			chain.send(l.Nonce)
			for !chain.mined(l.Nonce) && time.Now().Before(deadline) {
				time.Sleep(100 * time.Microsecond)
			}
			assert.True(t, chain.mined(l.Nonce), "nonce %d waits behind a gap", l.Nonce)
		}
	}

	var submissions, resets sync.WaitGroup
	for range 8 {
		submissions.Add(1)
		go func() {
			defer submissions.Done()
			for range 100 {
				submit(rand.IntN(8))
			}
		}()
	}
	done := make(chan struct{})
	go func() { submissions.Wait(); close(done) }()
	for range 2 {
		resets.Add(1)
		go func() {
			defer resets.Done()
			for {
				select {
				case <-done:
					return
				default:
					jitter()
					assert.NoError(t, m.Reset(ctx))
				}
			}
		}()
	}

	// the reporters' next rounds: they fill gaps while all others wait
	var rounds sync.WaitGroup
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for running := true; running; {
		select {
		case <-done:
			running = false
		case <-tick.C:
			rounds.Add(1)
			go func() { defer rounds.Done(); submit(2) }()
		}
	}
	resets.Wait()
	last := make(chan struct{})
	go func() { rounds.Wait(); close(last) }()
	for running := true; running; {
		select {
		case <-last:
			running = false
		case <-tick.C:
			submit(2)
		}
	}

	assert.Empty(t, chain.twice, "nonces sent twice")
}

// A lease taken before a Reset and not sent yet is not handed out again.
func TestResetKeepsLeaseTakenBefore(t *testing.T) {
	m, _ := newTestManager(t, 105)
	unsent := m.Acquire()
	require.NoError(t, m.Reset(context.Background())) // the node knows no 105

	assert.Equal(t, uint64(105), unsent.Nonce)
	assert.Equal(t, uint64(106), m.Acquire().Nonce)
}

// A lease taken during a Reset is not handed out again by the Reset queued
// behind it.
func TestQueuedResetKeepsLease(t *testing.T) {
	m, base := newTestManager(t, 105)
	_, answer := hangingReset(t, m, base)
	queued := make(chan error, 1)
	entered := make(chan struct{})
	go func() {
		close(entered)
		queued <- m.Reset(context.Background())
	}()
	<-entered
	unsent := m.Acquire()
	answer(105)
	require.NoError(t, <-queued)

	assert.Equal(t, uint64(105), unsent.Nonce)
	assert.Equal(t, uint64(106), m.Acquire().Nonce)
}
