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

	// resetMu serializes Resets. Taken before mu, held across the lookup.
	resetMu sync.Mutex
	// resetting is set while a Reset looks up the nonce; issued are the
	// leases handed out meanwhile.
	resetting bool
	issued    []*Lease
}

// Lease is a nonce handed out by Acquire. Pass it to Release only when the
// tx using it was certainly not broadcast. A lease can be released once.
type Lease struct {
	Nonce    uint64
	gen      uint64 // guarded by NonceManagerV2.mu
	released bool   // guarded by NonceManagerV2.mu
}

const (
	poolSize             = 100
	minimumNoncePoolSize = 10
	// resetTimeout bounds the nonce lookup of a Reset
	resetTimeout = 3 * time.Second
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

	if len(m.noncePool) < minimumNoncePoolSize {
		m.fillPool()
	}

	nonce := <-m.noncePool
	m.next = nonce + 1
	return m.lease(nonce)
}

// lease must be called with mu held.
func (m *NonceManagerV2) lease(nonce uint64) *Lease {
	l := &Lease{Nonce: nonce, gen: m.gen}
	if m.resetting {
		m.issued = append(m.issued, l)
	}
	return l
}

// Release hands back a nonce whose tx was never broadcast, so the next
// Acquire reuses it instead of leaving a gap. Leases from before a Reset,
// already released leases (the nonce may have been re-issued) and nonces not
// yet handed out are ignored.
func (m *NonceManagerV2) Release(l *Lease) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if l == nil || l.released || l.gen != m.gen || l.Nonce >= m.next {
		return
	}
	l.released = true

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
// A lease handed out during the lookup may be sent after the node answered, so
// its nonce must not be handed out again: it moves to the new generation (and
// can be released there), and the re-seeded nonces leave it out. One below the
// answer is used already and stays behind, like leases from before the Reset.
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
	issued := m.issued
	m.resetting, m.issued = false, nil
	if err != nil {
		return err
	}

	m.flushPool()
	m.released = nil
	m.next = currentNonce
	m.gen++

	kept := map[uint64]bool{}
	for _, l := range issued {
		// the pool only reaches a nonce poolSize ahead much later
		if l.released || l.Nonce < currentNonce || l.Nonce >= currentNonce+poolSize {
			continue
		}
		l.gen = m.gen
		kept[l.Nonce] = true
		m.next = max(m.next, l.Nonce+1)
	}
	for nonce := currentNonce; nonce < m.next; nonce++ {
		if !kept[nonce] {
			m.released = append(m.released, nonce)
		}
	}

	for i := uint64(0); i < poolSize; i++ {
		m.noncePool <- m.next + i
	}
	return nil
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
