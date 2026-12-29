package noncemanagerv2

import (
	"context"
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
	timeout time.Duration // left when called, 0 without a deadline
}

func (c *hangingClient) PendingNonceAt(ctx context.Context, a common.Address) (uint64, error) {
	if deadline, ok := ctx.Deadline(); ok {
		c.timeout = time.Until(deadline)
	}
	close(c.entered)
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
		m.client = base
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

// Leases handed out while Reset looks up the nonce: the ones the node doesn't
// know as used stay valid in the new pool, which leaves them out.
func TestResetKeepsLeasesIssuedMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pending uint64 // answered after 100-104 were taken before, 105-107 during the lookup
		release int    // index of the lease released after the Reset, -1: none
		want    []uint64
	}{
		{"earlier nonces lost", 102, -1, []uint64{102, 103, 104, 108, 109}},
		{"earlier nonces lost, one released", 102, 1, []uint64{102, 103, 104, 106, 108, 109}},
		{"nothing lost", 105, -1, []uint64{108, 109}},
		{"some sent before the answer", 106, -1, []uint64{108, 109}},
		{"used nonce not released", 106, 0, []uint64{108, 109}},
		{"pool behind the chain", 120, 0, []uint64{120, 121}},
		{"pool far ahead of the answer", 2, -1, []uint64{2, 3, 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, base := newTestManager(t, 100)
			for range 5 {
				m.Acquire()
			}
			_, answer := hangingReset(t, m, base)
			var during []*Lease
			for i := range 3 {
				during = append(during, m.Acquire())
				require.Equal(t, uint64(105+i), during[i].Nonce)
			}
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

// Within a generation no nonce is held twice, whatever Resets race.
func TestConcurrentReset(t *testing.T) {
	m, base := newTestManager(t, 0)
	var mu sync.Mutex
	var leases []*Lease

	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				l := m.Acquire()
				if (i+w)%3 == 0 {
					m.Release(l)
				}
				mu.Lock()
				leases = append(leases, l)
				mu.Unlock()
			}
		}()
	}
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				base.setNonce(uint64(i * 5))
				assert.NoError(t, m.Reset(context.Background()))
			}
		}()
	}
	wg.Wait()

	held := map[[2]uint64]bool{}
	for _, l := range leases {
		if l.released {
			continue
		}
		key := [2]uint64{l.gen, l.Nonce}
		assert.False(t, held[key], "nonce %d held twice in generation %d", l.Nonce, l.gen)
		held[key] = true
	}
}
