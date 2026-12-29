package noncemanagerv2

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/chain/utils"
)

type NonceManagerV2 struct {
	noncePool chan uint64
	client    utils.ClientInterface
	wallet    string
	mu        sync.Mutex

	// released holds nonces handed back via Release (tx never broadcast),
	// sorted ascending. They are handed out again before the pool.
	released []uint64
	// next is the next nonce the pool would hand out; every released
	// nonce of the current generation is below it.
	next uint64
	// gen changes on Reset so a lease taken before a reset can't be
	// released into the re-seeded pool (it could duplicate a pool nonce).
	// Starts at 1 so a zero-value Lease is never accepted.
	gen uint64

	// resetMu serializes Resets: a slow one must not re-seed from an answer
	// older than leases ended since. Taken before mu, held across the lookup.
	resetMu sync.Mutex
	// resetting is set while a Reset looks up the nonce
	resetting bool
	// open leases: not released or ended, or ended during the current lookup
	open map[*Lease]struct{}
	// skip holds the nonces the pool leaves out (see Reset)
	skip map[uint64]bool
}

// Lease is a nonce handed out by Acquire. Pass it to Release only when the
// tx using it was certainly not broadcast. A lease can be released once. Pass
// it to End, released or not, when done with the nonce.
type Lease struct {
	Nonce uint64
	at    time.Time
	// guarded by NonceManagerV2.mu
	gen      uint64
	released bool
	ended    bool
}

const (
	poolSize             = 100
	minimumNoncePoolSize = 10
	// resetTimeout bounds the nonce lookup of a Reset
	resetTimeout = 3 * time.Second
	// leaseMax is how long a lease is open at most. A submission holds a nonce
	// for less than 30 s (delegator 10 s, mining 10 s, lookups after a timeout
	// 9 s) unless the send hangs.
	leaseMax = 30 * time.Second
)

func New(ctx context.Context, client utils.ClientInterface, wallet string) (*NonceManagerV2, error) {
	if client == nil {
		return nil, errors.New("empty client")
	}

	if wallet == "" {
		return nil, errors.New("empty wallet")
	}

	pool := make(chan uint64, poolSize)
	currentNonce, err := utils.GetNonceFromPk(ctx, wallet, client)
	if err != nil {
		return nil, err
	}

	for i := uint64(0); i < poolSize; i++ {
		pool <- currentNonce + i
	}

	return &NonceManagerV2{
		noncePool: pool,
		client:    client,
		wallet:    wallet,
		next:      currentNonce,
		gen:       1,
		open:      map[*Lease]struct{}{},
	}, nil
}

// Acquire returns the lowest released nonce if any, else the next pool nonce.
func (m *NonceManagerV2) Acquire() *Lease {
	m.mu.Lock()
	defer m.mu.Unlock()

	if len(m.released) > 0 {
		nonce := m.released[0]
		m.released = slices.Delete(m.released, 0, 1)
		return m.lease(nonce)
	}

	for {
		if len(m.noncePool) < minimumNoncePoolSize {
			m.fillPool()
		}

		nonce := <-m.noncePool
		m.next = nonce + 1
		if !m.skip[nonce] {
			return m.lease(nonce)
		}
	}
}

// lease must be called with mu held.
func (m *NonceManagerV2) lease(nonce uint64) *Lease {
	l := &Lease{Nonce: nonce, at: time.Now(), gen: m.gen}
	m.open[l] = struct{}{}
	return l
}

// End marks l as done: its tx is mined, given up, or was never sent. Until then
// no Reset hands its nonce out again.
func (m *NonceManagerV2) End(l *Lease) {
	m.mu.Lock()
	defer m.mu.Unlock()

	l.ended = true
	if !m.resetting {
		delete(m.open, l)
	}
}

// Release hands back a nonce whose tx was never broadcast, so the next
// Acquire reuses it instead of leaving a gap. Leases from before a Reset,
// already released leases (the nonce may have been re-issued) and nonces not
// yet handed out are ignored.
func (m *NonceManagerV2) Release(l *Lease) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if l == nil || l.released || l.gen != m.gen {
		return
	}
	if l.Nonce >= m.next {
		// not handed out yet in this generation: if skipped, no longer
		if m.skip[l.Nonce] {
			l.released = true
			delete(m.skip, l.Nonce)
			delete(m.open, l)
		}
		return
	}
	l.released = true
	delete(m.open, l)

	i, found := slices.BinarySearch(m.released, l.Nonce)
	if found {
		return
	}
	m.released = slices.Insert(m.released, i, l.Nonce)
}

// Reset re-seeds the pool from the account's pending nonce. The lookup runs
// without mu, so Acquire and Release go on with the old pool meanwhile; if it
// fails the old pool stays.
//
// The node may not know the tx of a lease open at any time during the lookup:
// not sent yet, sent after it answered, or waiting behind a gap. The re-seeded
// pool skips the nonces of these leases, and they move to the new generation,
// so they can still be released. One below the answer is used already: the pool
// never gets there, and it stays behind so that releasing it does nothing.
//
// A gap still heals: a nonce is skipped only while its lease is open. A lost
// tx's lease ends at the latest when waiting for it times out, and counts as
// ended after leaseMax if its holder hangs, so a later Reset hands it out.
func (m *NonceManagerV2) Reset(ctx context.Context) error {
	m.resetMu.Lock()
	defer m.resetMu.Unlock()

	m.mu.Lock()
	m.resetting = true
	m.mu.Unlock()

	lookupCtx, cancel := context.WithTimeout(ctx, resetTimeout)
	defer cancel()
	currentNonce, err := utils.GetNonceFromPk(lookupCtx, m.wallet, m.client)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.resetting = false
	if err == nil {
		m.flushPool()
		m.released = nil
		m.next = currentNonce
		m.gen++
		m.skip = map[uint64]bool{}
		for i := uint64(0); i < poolSize; i++ {
			m.noncePool <- currentNonce + i
		}
	}

	for l := range m.open {
		if time.Since(l.at) > leaseMax {
			delete(m.open, l)
			continue
		}
		if err == nil && l.Nonce >= currentNonce {
			l.gen = m.gen
			m.skip[l.Nonce] = true
		}
		if l.ended {
			delete(m.open, l)
		}
	}
	return err
}

func (m *NonceManagerV2) fillPool() {
	nonce := <-m.noncePool
	pool := make(chan uint64, poolSize)
	for i := 0; i < poolSize; i++ {
		pool <- nonce + uint64(i)
	}
	m.noncePool = pool
}

func (m *NonceManagerV2) flushPool() {
	for len(m.noncePool) > 0 {
		<-m.noncePool
	}
}
