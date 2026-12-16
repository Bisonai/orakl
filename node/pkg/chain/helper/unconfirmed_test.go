package helper

import (
	"context"
	"errors"
	"math/big"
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

// slowFakeClient accepts txs but never returns a receipt. next is the
// account's next nonce on the chain, pending txs included.
type slowFakeClient struct {
	*nonceFakeClient
	next    uint64
	nextErr error
	sendErr error
}

func (c *slowFakeClient) PendingNonceAt(context.Context, common.Address) (uint64, error) {
	return c.next, c.nextErr
}
func (c *slowFakeClient) SendTransaction(context.Context, *types.Transaction) error {
	return c.sendErr
}
func (c *slowFakeClient) TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error) {
	return nil, kaia.NotFound
}

func TestSubmitTimeout(t *testing.T) {
	// the first tx uses nonce 100
	for _, tc := range []struct {
		name        string
		client      slowFakeClient
		unconfirmed bool
		result      string
	}{
		{"pending or mined", slowFakeClient{next: 101}, true, submission.ResultUnconfirmed},
		{"never arrived: gap", slowFakeClient{next: 100}, false, submission.ResultFailed},
		{"earlier gap", slowFakeClient{next: 98}, false, submission.ResultFailed},
		{"nonce lookup fails", slowFakeClient{next: 101, nextErr: errFakeRPC}, false, submission.ResultFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			submission.Register()
			h, base := newNonceTestHelper(t)
			tc.client.nonceFakeClient = base
			tc.client.sendErr = context.DeadlineExceeded // as the wait for mining, without the 10 s
			h.client = &tc.client
			before := resultCount(t, submission.PurposeSubmit, tc.result)

			err := h.SubmitDelegatedFallbackDirect(context.Background(), "0x1234", testSubmitFunc, big.NewInt(1))

			assert.Equal(t, tc.unconfirmed, errors.Is(err, errorSentinel.ErrChainTransactionUnconfirmed))
			// DeadlineExceeded makes the reporter reset the nonce pool
			assert.Equal(t, !tc.unconfirmed, errors.Is(err, context.DeadlineExceeded))
			assert.Equal(t, before+1, resultCount(t, submission.PurposeSubmit, tc.result))
		})
	}
}

// The real wait for mining ends in the error the check looks for.
func TestSubmitMineWaitTimeout(t *testing.T) {
	t.Parallel()
	h, base := newNonceTestHelper(t)
	h.client = &slowFakeClient{nonceFakeClient: base, next: 101}
	start := time.Now()
	err := h.SubmitDelegatedFallbackDirect(context.Background(), "0x1234", testSubmitFunc, big.NewInt(1))
	require.ErrorIs(t, err, errorSentinel.ErrChainTransactionUnconfirmed)
	assert.Greater(t, time.Since(start), 5*time.Second)
}

func TestSubmitCancelledIsNotUnconfirmed(t *testing.T) {
	h, base := newNonceTestHelper(t)
	h.client = &slowFakeClient{nonceFakeClient: base, next: 101, sendErr: context.DeadlineExceeded}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	err := h.SubmitDelegatedFallbackDirect(ctx, "0x1234", testSubmitFunc, big.NewInt(1))
	assert.NotErrorIs(t, err, errorSentinel.ErrChainTransactionUnconfirmed)
}
