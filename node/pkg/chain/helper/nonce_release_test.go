package helper

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"sync"
	"testing"

	"bisonai.com/orakl/node/pkg/chain/noncemanagerv2"
	metricnames "bisonai.com/orakl/node/pkg/metrics/names"
	"bisonai.com/orakl/node/pkg/metrics/submission"
	"github.com/kaiachain/kaia"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/crypto"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errFakeRPC = errors.New("fake rpc error")

// nonceFakeClient fails SuggestGasPrice on the listed call numbers (1-based)
// and fails every SendTransaction, recording the sent nonces.
type nonceFakeClient struct {
	mu          sync.Mutex
	gasCalls    int
	failGasCall map[int]bool
	sent        []uint64
}

func (c *nonceFakeClient) Close() {}
func (c *nonceFakeClient) PendingNonceAt(context.Context, common.Address) (uint64, error) {
	return 100, nil
}
func (c *nonceFakeClient) SuggestGasPrice(context.Context) (*big.Int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gasCalls++
	if c.failGasCall[c.gasCalls] {
		return nil, errFakeRPC
	}
	return big.NewInt(25), nil
}
func (c *nonceFakeClient) EstimateGas(context.Context, kaia.CallMsg) (uint64, error) {
	return 100000, nil
}
func (c *nonceFakeClient) SendTransaction(_ context.Context, tx *types.Transaction) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, tx.Nonce())
	return errFakeRPC
}
func (c *nonceFakeClient) CallContract(context.Context, kaia.CallMsg, *big.Int) ([]byte, error) {
	return nil, nil
}
func (c *nonceFakeClient) NetworkID(context.Context) (*big.Int, error) { return nil, nil }
func (c *nonceFakeClient) CodeAt(context.Context, common.Address, *big.Int) ([]byte, error) {
	return nil, nil
}
func (c *nonceFakeClient) TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error) {
	return nil, nil
}
func (c *nonceFakeClient) BlockNumber(context.Context) (*big.Int, error) { return nil, nil }
func (c *nonceFakeClient) SubscribeFilterLogs(context.Context, kaia.FilterQuery, chan<- types.Log) (kaia.Subscription, error) {
	return nil, nil
}
func (c *nonceFakeClient) SubscribeNewHead(context.Context, chan<- *types.Header) (kaia.Subscription, error) {
	return nil, nil
}

const testSubmitFunc = "submit(uint256)"

func newNonceTestHelper(t *testing.T, failGasCall ...int) (*ChainHelper, *nonceFakeClient) {
	t.Helper()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	wallet := hex.EncodeToString(crypto.FromECDSA(key))
	fail := map[int]bool{}
	for _, n := range failGasCall {
		fail[n] = true
	}
	client := &nonceFakeClient{failGasCall: fail}
	nm, err := noncemanagerv2.New(context.Background(), client, wallet)
	require.NoError(t, err)
	// no delegatorUrl: delegator signing always fails -> direct fallback
	return &ChainHelper{client: client, wallet: wallet, chainID: big.NewInt(1001), noncemanager: nm}, client
}

func TestSubmitDelegatedReleasesNonceOnDelegatedBuildError(t *testing.T) {
	h, client := newNonceTestHelper(t, 1)
	ctx := context.Background()

	err := h.SubmitDelegatedFallbackDirect(ctx, "0x1234", testSubmitFunc, big.NewInt(1))
	require.ErrorIs(t, err, errFakeRPC)

	// next submission must reuse nonce 100 instead of leaving a gap
	_ = h.SubmitDelegatedFallbackDirect(ctx, "0x1234", testSubmitFunc, big.NewInt(1))
	assert.Equal(t, []uint64{100}, client.sent)
}

func TestSubmitDelegatedReleasesNonceOnFallbackBuildError(t *testing.T) {
	// call 1 = fee-delegated build ok, call 2 = direct fallback build fails
	h, client := newNonceTestHelper(t, 2)
	ctx := context.Background()

	err := h.SubmitDelegatedFallbackDirect(ctx, "0x1234", testSubmitFunc, big.NewInt(1))
	require.ErrorIs(t, err, errFakeRPC)
	assert.Empty(t, client.sent)

	_ = h.SubmitDelegatedFallbackDirect(ctx, "0x1234", testSubmitFunc, big.NewInt(1))
	assert.Equal(t, []uint64{100}, client.sent)
}

func TestSubmitDelegatedKeepsNonceOnSendError(t *testing.T) {
	h, client := newNonceTestHelper(t)
	ctx := context.Background()

	// send errors are ambiguous: the nonce must not be reused
	_ = h.SubmitDelegatedFallbackDirect(ctx, "0x1234", testSubmitFunc, big.NewInt(1))
	_ = h.SubmitDelegatedFallbackDirect(ctx, "0x1234", testSubmitFunc, big.NewInt(1))
	assert.Equal(t, []uint64{100, 101}, client.sent)
}

func resultCount(t *testing.T, purpose, result string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() != metricnames.ReporterResults {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels[metricnames.PurposeLabel] == purpose && labels[metricnames.ResultLabel] == result {
				return m.GetCounter().GetValue()
			}
		}
	}
	require.Failf(t, "series not found", "%s %s", purpose, result)
	return 0
}

// minedFakeClient accepts every send and returns a receipt with status.
type minedFakeClient struct {
	*nonceFakeClient
	status uint
}

func (c *minedFakeClient) SendTransaction(context.Context, *types.Transaction) error { return nil }
func (c *minedFakeClient) TransactionReceipt(context.Context, common.Hash) (*types.Receipt, error) {
	return &types.Receipt{Status: c.status}, nil
}

func TestSubmitDelegatedCountsResult(t *testing.T) {
	submission.Register()
	for _, tc := range []struct {
		name         string
		setup        func(h *ChainHelper, c *nonceFakeClient)
		failGasCalls []int
		result       string
	}{
		{"mined", func(h *ChainHelper, c *nonceFakeClient) { h.client = &minedFakeClient{c, 1} }, nil, submission.ResultOK},
		{"reverted", func(h *ChainHelper, c *nonceFakeClient) { h.client = &minedFakeClient{c, 0} }, nil, submission.ResultFailed},
		{"send error", nil, nil, submission.ResultFailed},
		{"delegated build error", nil, []int{1}, submission.ResultFailed},
		{"fallback build error", nil, []int{2}, submission.ResultFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, client := newNonceTestHelper(t, tc.failGasCalls...)
			if tc.setup != nil {
				tc.setup(h, client)
			}
			other := submission.ResultOK
			if tc.result == submission.ResultOK {
				other = submission.ResultFailed
			}
			before := resultCount(t, submission.PurposeSubmit, tc.result)
			otherBefore := resultCount(t, submission.PurposeSubmit, other)

			_ = h.SubmitDelegatedFallbackDirect(context.Background(), "0x1234", testSubmitFunc, big.NewInt(1))

			assert.Equal(t, before+1, resultCount(t, submission.PurposeSubmit, tc.result))
			assert.Equal(t, otherBefore, resultCount(t, submission.PurposeSubmit, other))
		})
	}
}

func TestMakeDirectTxReleasesNonceOnBuildError(t *testing.T) {
	h, _ := newNonceTestHelper(t, 2)
	ctx := context.Background()

	tx, err := h.MakeDirectTx(ctx, "0x1234", testSubmitFunc, big.NewInt(1))
	require.NoError(t, err)
	assert.Equal(t, uint64(100), tx.Nonce())

	_, err = h.MakeDirectTx(ctx, "0x1234", testSubmitFunc, big.NewInt(1))
	require.ErrorIs(t, err, errFakeRPC)

	tx, err = h.MakeDirectTx(ctx, "0x1234", testSubmitFunc, big.NewInt(1))
	require.NoError(t, err)
	assert.Equal(t, uint64(101), tx.Nonce())
}
