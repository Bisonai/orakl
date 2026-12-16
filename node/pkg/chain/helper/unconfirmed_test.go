package helper

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/metrics/submission"
	"github.com/kaiachain/kaia"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slowFakeClient accepts txs. next is the account's next nonce as the node
// answers it, pending txs included; receipt is nil until the tx is mined.
type slowFakeClient struct {
	*nonceFakeClient
	next    uint64
	nextErr error
	receipt *types.Receipt
}

func (c *slowFakeClient) PendingNonceAt(context.Context, common.Address) (uint64, error) {
	return c.next, c.nextErr
}
func (c *slowFakeClient) SendTransaction(context.Context, *types.Transaction) error { return nil }
func (c *slowFakeClient) TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error) {
	if c.receipt == nil {
		return nil, kaia.NotFound
	}
	return c.receipt, nil
}

var errTimedOut = fmt.Errorf("%w: %w", errorSentinel.ErrChainMineTimeout, context.DeadlineExceeded)

func newTimedOutTest(t *testing.T, client *slowFakeClient) (*ChainHelper, *types.Transaction) {
	t.Helper()
	h, base := newNonceTestHelper(t)
	tx, err := h.MakeDirectTx(context.Background(), "0x1234", testSubmitFunc, big.NewInt(1))
	require.NoError(t, err)
	require.Equal(t, uint64(100), tx.Nonce())
	client.nonceFakeClient = base
	h.client = client
	return h, tx
}

func TestCheckTimedOut(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client slowFakeClient
		err    error
		want   error // errTimedOut makes the reporter reset the nonce pool
	}{
		{"pending", slowFakeClient{next: 101}, errTimedOut, errorSentinel.ErrChainTransactionUnconfirmed},
		{"mined since", slowFakeClient{next: 101, receipt: &types.Receipt{Status: 1}}, errTimedOut, nil},
		{"reverted since", slowFakeClient{next: 101, receipt: &types.Receipt{Status: 0}}, errTimedOut, errorSentinel.ErrChainTransactionFail},
		{"lost", slowFakeClient{next: 100}, errTimedOut, errTimedOut},
		{"earlier gap", slowFakeClient{next: 98}, errTimedOut, errTimedOut},
		{"nonce lookup fails", slowFakeClient{next: 101, nextErr: errFakeRPC}, errTimedOut, errTimedOut},
		{"send timed out, nonce used by another tx", slowFakeClient{next: 105}, context.DeadlineExceeded, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, tx := newTimedOutTest(t, &tc.client)
			assert.Equal(t, tc.want, h.checkTimedOut(context.Background(), tx, tc.err))
		})
	}
}

// A node that holds a tx the others never got must not block resets forever.
func TestCheckTimedOutResetsWhenTxStaysUnmined(t *testing.T) {
	client := &slowFakeClient{next: 101}
	h, tx := newTimedOutTest(t, client)
	check := func() error { return h.checkTimedOut(context.Background(), tx, errTimedOut) }
	age := func() { h.unconfirmedSince = h.unconfirmedSince.Add(-unconfirmedMax - time.Second) }

	require.Equal(t, errorSentinel.ErrChainTransactionUnconfirmed, check())
	require.Equal(t, errorSentinel.ErrChainTransactionUnconfirmed, check())

	age()
	var resets atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if errors.Is(check(), errorSentinel.ErrChainMineTimeout) {
				resets.Add(1)
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, int32(1), resets.Load(), "one reset per unconfirmedMax")
}

// Two slow txs far apart are not one long stall: the first was mined.
func TestUnconfirmedTooLongIgnoresMinedTx(t *testing.T) {
	client := &slowFakeClient{next: 101}
	h, _ := newTimedOutTest(t, client)
	ctx, now := context.Background(), time.Now()

	require.False(t, h.unconfirmedTooLong(ctx, common.Hash{1}, now))
	client.receipt = &types.Receipt{Status: 1}
	now = now.Add(2 * unconfirmedMax)
	assert.False(t, h.unconfirmedTooLong(ctx, common.Hash{2}, now))

	client.receipt = nil
	assert.True(t, h.unconfirmedTooLong(ctx, common.Hash{3}, now.Add(2*unconfirmedMax)))
}

// The whole path, with the real wait for mining.
func TestSubmitNotMinedInTime(t *testing.T) {
	submission.Register()
	client := &slowFakeClient{next: 101}
	h, base := newNonceTestHelper(t)
	client.nonceFakeClient = base
	h.client = client
	before := resultCount(t, submission.PurposeSubmit, submission.ResultUnconfirmed)

	err := h.SubmitDelegatedFallbackDirect(context.Background(), "0x1234", testSubmitFunc, big.NewInt(1))

	require.ErrorIs(t, err, errorSentinel.ErrChainTransactionUnconfirmed)
	assert.NotErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, before+1, resultCount(t, submission.PurposeSubmit, submission.ResultUnconfirmed))
}
