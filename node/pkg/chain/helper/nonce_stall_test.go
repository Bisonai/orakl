package helper

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"syscall"
	"testing"
	"time"

	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"github.com/kaiachain/kaia"
	"github.com/kaiachain/kaia/blockchain"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// orderedClient mines txs in nonce order from 100 on, at once: one behind a
// missing nonce waits for it.
type orderedClient struct {
	*nonceFakeClient
	// onGasPrice and onSend run before the call number (1-based) answers;
	// their error is the answer. A tx whose send fails isn't accepted.
	onGasPrice func(call int) error
	onSend     func(call int) error

	mu       sync.Mutex
	gasCalls int
	attempts []uint64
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
	c.attempts = append(c.attempts, tx.Nonce())
	call := len(c.attempts)
	c.mu.Unlock()
	if c.onSend != nil {
		if err := c.onSend(call); err != nil {
			return err
		}
	}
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

func (c *orderedClient) sendAttempts() []uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]uint64(nil), c.attempts...)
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
				require.Eventually(t, func() bool { return len(c.sendAttempts()) == 1 }, 5*time.Second, time.Millisecond)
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

// The nonce of a tx the node refused goes to the next submission, which frees
// the batch already sent with a higher nonce.
func TestRejectedSendDoesNotStallSibling(t *testing.T) {
	h, c := newStallTest(t)
	sending, reject := make(chan struct{}), make(chan struct{})
	c.onSend = func(call int) error {
		if call > 1 {
			return nil
		}
		close(sending)
		<-reject
		return blockchain.ErrGasPriceBelowBaseFee
	}

	first := submitAsync(h)
	<-sending
	sibling := submitAsync(h)
	require.Eventually(t, func() bool { return len(c.sendAttempts()) == 2 }, 5*time.Second, time.Millisecond)
	close(reject)
	require.EqualError(t, (<-first).err, blockchain.ErrGasPriceBelowBaseFee.Error())

	next := submitAsync(h)
	r := <-sibling
	assert.NoError(t, r.err)
	assert.Less(t, r.took, stallMineWait/2, "sibling waited for the refused nonce")
	assert.NoError(t, (<-next).err)
	assert.Equal(t, []uint64{100, 101, 100}, c.sendAttempts())
}

// rpcSend returns what the Kaia client returns when the node answers
// kaia_sendRawTransaction with message.
func rpcSend(t *testing.T, message string) error {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": message}})
	}))
	defer server.Close()
	client, err := dialFuncs[Kaia](server.URL)
	require.NoError(t, err)
	defer client.Close()
	err = client.SendTransaction(context.Background(), types.NewTransaction(0, common.Address{}, big.NewInt(0), 0, big.NewInt(0), nil))
	require.Error(t, err)
	return err
}

// Only a tx the node certainly did not accept gives its nonce back.
func TestNonceReusedOnlyIfRefused(t *testing.T) {
	refused := []error{
		blockchain.ErrGasPriceBelowBaseFee,
		blockchain.ErrInvalidUnitPrice,
		blockchain.ErrInsufficientFunds,
		blockchain.ErrInsufficientFundsFrom,
		blockchain.ErrInsufficientFundsFeePayer,
		blockchain.ErrIntrinsicGas,
		blockchain.ErrGasLimit,
		blockchain.ErrInvalidChainId,
		blockchain.ErrTxPoolOverflow,
		types.ErrSender(types.ErrInvalidSigSender),
		types.ErrFeePayer(types.ErrInvalidSigFeePayer),
	}
	ambiguous := []error{
		blockchain.ErrNonceTooLow,
		blockchain.ErrAlreadyNonceExistInPool,
		blockchain.ErrReplaceUnderpriced,
		blockchain.ErrUnderpriced,
		errors.New("known transaction: 0123"),
		errors.New("already known"),
		errors.New("request timed out"),
		errors.New("internal error"),
	}
	check := func(sendErr error, want []uint64) {
		t.Run(sendErr.Error(), func(t *testing.T) {
			h, c := newStallTest(t)
			c.onSend = func(int) error { return sendErr }
			require.ErrorIs(t, submitTest(h), sendErr)
			require.ErrorIs(t, submitTest(h), sendErr)
			assert.Equal(t, want, c.sendAttempts())
		})
	}
	for _, err := range refused {
		check(rpcSend(t, err.Error()), []uint64{100, 100})
	}
	for _, err := range ambiguous {
		check(rpcSend(t, err.Error()), []uint64{100, 101})
	}
	for _, err := range []error{context.DeadlineExceeded, io.EOF, syscall.ECONNRESET} {
		check(err, []uint64{100, 101})
	}
}

// A refused replacement says nothing about the version sent before: the nonce
// stays taken.
func TestNonceKeptWhenReplacementRefused(t *testing.T) {
	h, c := newReplaceTest(t, g(27.5), outbidMarket)
	h.mineWait = 200 * time.Millisecond
	c.sendErr = blockchain.ErrGasPriceBelowBaseFee // from the second send on

	require.ErrorIs(t, submitTest(h), errorSentinel.ErrChainMineTimeout)
	c.mu.Lock()
	require.Greater(t, c.attempts, 1)
	c.mu.Unlock()
	assert.Equal(t, uint64(101), h.noncemanager.Acquire().Nonce)
}

// The gas price is looked up once, before the nonce is taken.
func TestGasPriceLookups(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fail  func(int32) bool
		calls int
	}{
		{"delegated", nil, 1},
		{"direct fallback", func(int32) bool { return true }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, c := newStallTest(t)
			h.delegatorUrl = echoDelegator(t, tc.fail)
			require.NoError(t, submitTest(h))
			assert.Equal(t, tc.calls, c.gasCalls)
		})
	}
}

// While a submission runs a Reset doesn't hand out its nonce again; once it
// failed, a Reset does.
func TestResetDuringSubmission(t *testing.T) {
	h, c := newStallTest(t)
	sending, fail := make(chan struct{}), make(chan struct{})
	c.onSend = func(call int) error {
		if call == 1 {
			close(sending)
			<-fail
			return errFakeRPC
		}
		return nil
	}

	lost := submitAsync(h)
	<-sending
	require.NoError(t, h.FlushNoncePool(context.Background()))
	waiting := submitAsync(h)
	require.Eventually(t, func() bool { return len(c.sendAttempts()) == 2 }, 5*time.Second, time.Millisecond)
	close(fail)
	require.ErrorIs(t, (<-lost).err, errFakeRPC)
	require.NoError(t, h.FlushNoncePool(context.Background()))

	require.NoError(t, submitTest(h))
	require.NoError(t, (<-waiting).err)
	assert.Equal(t, []uint64{100, 101, 100}, c.sendAttempts())
}
