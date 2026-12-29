package noncemanagerv2

import (
	"context"
	"testing"
	"time"

	"github.com/kaiachain/kaia/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hangingClient's PendingNonceAt answers only when its context ends.
type hangingClient struct {
	*fakeClient
	entered chan struct{}
}

func (c *hangingClient) PendingNonceAt(ctx context.Context, _ common.Address) (uint64, error) {
	close(c.entered)
	<-ctx.Done()
	return 0, ctx.Err()
}

// A hanging nonce lookup during Reset holds up Acquire for resetTimeout at
// most. The pool stays, and the next Reset works.
func TestHangingResetReleasesAcquire(t *testing.T) {
	t.Parallel()
	m, base := newTestManager(t, 100)
	hanging := &hangingClient{fakeClient: base, entered: make(chan struct{})}
	m.client = hanging
	ctx, cancel := context.WithTimeout(context.Background(), 2*resetTimeout)
	defer cancel()
	reset := make(chan error, 1)
	go func() { reset <- m.Reset(ctx) }()
	<-hanging.entered

	start := time.Now()
	assert.Equal(t, uint64(100), m.Acquire().Nonce)
	assert.Less(t, time.Since(start), resetTimeout*3/2, "Acquire waited for the lookup of Reset")
	require.ErrorIs(t, <-reset, context.DeadlineExceeded)

	m.client = base
	base.setNonce(120)
	require.NoError(t, m.Reset(context.Background()))
	assert.Equal(t, uint64(120), m.Acquire().Nonce)
}
