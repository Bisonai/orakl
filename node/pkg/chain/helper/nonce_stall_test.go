package helper

import (
	"context"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/kaiachain/kaia"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// orderedClient mines txs in nonce order from 100 on, at once: one behind a
// missing nonce waits for it.
type orderedClient struct {
	*nonceFakeClient
	// onGasPrice runs before lookup number call (1-based) answers; its error
	// is the answer
	onGasPrice func(call int) error

	mu       sync.Mutex
	gasCalls int
	accepted map[uint64]common.Hash
}

func (c *orderedClient) SuggestGasPrice(context.Context) (*big.Int, error) {
	c.mu.Lock()
	c.gasCalls++
	call := c.gasCalls
	c.mu.Unlock()
	if c.onGasPrice != nil {
		if err := c.onGasPrice(call); err != nil {
			return nil, err
		}
	}
	return g(27.5), nil
}

func (c *orderedClient) SendTransaction(_ context.Context, tx *types.Transaction) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accepted[tx.Nonce()] = tx.Hash()
	return nil
}

func (c *orderedClient) TransactionReceipt(_ context.Context, h common.Hash) (*types.Receipt, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for nonce := uint64(100); ; nonce++ {
		accepted, ok := c.accepted[nonce]
		if !ok {
			return nil, kaia.NotFound
		}
		if accepted == h {
			return &types.Receipt{Status: types.ReceiptStatusSuccessful, TxHash: h}, nil
		}
	}
}

func (c *orderedClient) sent() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.accepted)
}

const stallMineWait = 2 * time.Second

func newStallTest(t *testing.T) (*ChainHelper, *orderedClient) {
	t.Helper()
	h, _ := newReplaceTest(t, g(27.5), nil)
	c := &orderedClient{nonceFakeClient: &nonceFakeClient{}, accepted: map[uint64]common.Hash{}}
	h.client = c
	h.prices = nil
	h.mineWait = stallMineWait
	return h, c
}

type submitResult struct {
	err  error
	took time.Duration
}

func submitAsync(h *ChainHelper) <-chan submitResult {
	done := make(chan submitResult, 1)
	go func() {
		start := time.Now()
		err := submitTest(h)
		done <- submitResult{err, time.Since(start)}
	}()
	return done
}

// A batch whose gas price lookup is slow or fails doesn't hold up a batch of
// the same round.
func TestGasPriceLookupDoesNotStallSibling(t *testing.T) {
	for name, lookupErr := range map[string]error{"fails": errFakeRPC, "slow": nil} {
		t.Run(name, func(t *testing.T) {
			h, c := newStallTest(t)
			looking, answer := make(chan struct{}), make(chan struct{})
			c.onGasPrice = func(call int) error {
				if call > 1 {
					return nil
				}
				close(looking)
				<-answer
				return lookupErr
			}

			first := submitAsync(h)
			<-looking
			sibling := submitAsync(h)
			if lookupErr != nil {
				require.Eventually(t, func() bool { return c.sent() == 1 }, 5*time.Second, time.Millisecond)
				close(answer)
			} else {
				time.AfterFunc(stallMineWait*3/4, func() { close(answer) })
			}

			r := <-sibling
			assert.NoError(t, r.err)
			assert.Less(t, r.took, stallMineWait/2, "sibling waited for the nonce of the first batch")
			assert.ErrorIs(t, (<-first).err, lookupErr)
		})
	}
}

// Looking the gas price up first adds no lookup.
func TestGasPriceLookups(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fail  func(int32) bool
		calls int
	}{
		{"delegated", nil, 1},
		{"direct fallback", func(int32) bool { return true }, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, c := newStallTest(t)
			h.delegatorUrl = echoDelegator(t, tc.fail)
			require.NoError(t, submitTest(h))
			assert.Equal(t, tc.calls, c.gasCalls)
		})
	}
}
