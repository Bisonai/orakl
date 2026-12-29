package helper

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"bisonai.com/orakl/node/pkg/chain/noncemanagerv2"
	"bisonai.com/orakl/node/pkg/chain/utils"
	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/metrics/submission"
	"bisonai.com/orakl/node/pkg/secrets"
	"bisonai.com/orakl/node/pkg/utils/request"
	"github.com/kaiachain/kaia"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/kaiachain/kaia/crypto"
	"github.com/rs/zerolog/log"
)

func setProviderAndReporter(config *ChainHelperConfig, blockchainType BlockchainType) error {
	switch blockchainType {
	case Kaia:
		if config.ProviderUrl == "" {
			config.ProviderUrl = secrets.GetSecret(KaiaProviderUrl)
			if config.ProviderUrl == "" {
				log.Error().Msg("provider url not set")
				return errorSentinel.ErrChainProviderUrlNotFound
			}
		}

		if config.ReporterPk == "" {
			config.ReporterPk = secrets.GetSecret(KaiaReporterPk)
			if config.ReporterPk == "" {
				log.Warn().Msg("reporter pk not set")
			}
		}
	case Ethereum:
		if config.ProviderUrl == "" {
			config.ProviderUrl = secrets.GetSecret(EthProviderUrl)
			if config.ProviderUrl == "" {
				log.Error().Msg("provider url not set")
				return errorSentinel.ErrChainProviderUrlNotFound
			}
		}

		if config.ReporterPk == "" {
			config.ReporterPk = secrets.GetSecret(EthReporterPk)
			if config.ReporterPk == "" {
				log.Warn().Msg("reporter pk not set")
			}
		}
	default:
		return errorSentinel.ErrChainReporterUnsupportedChain
	}

	return nil
}

func NewChainHelper(ctx context.Context, opts ...ChainHelperOption) (*ChainHelper, error) {
	config := &ChainHelperConfig{
		BlockchainType: Kaia,
	}
	for _, opt := range opts {
		opt(config)
	}

	err := setProviderAndReporter(config, config.BlockchainType)
	if err != nil {
		return nil, err
	}

	// the token is only used with a delegator: without DELEGATOR_URL it is
	// ignored; with it, a bad token fails every helper (fail fast at startup)
	delegatorUrl := os.Getenv(EnvDelegatorUrl)
	var delegatorToken string
	if delegatorUrl != "" {
		delegatorToken, err = parseDelegatorToken(secrets.GetSecret(DelegatorToken))
		if err != nil {
			return nil, err
		}
	}

	primaryClient, err := dialFuncs[config.BlockchainType](config.ProviderUrl)
	if err != nil {
		return nil, err
	}

	chainID, err := utils.GetChainID(ctx, primaryClient)
	if err != nil {
		log.Error().Err(err).Msg("failed to get chain id")
		primaryClient.Close()
		return nil, err
	}

	wallet := strings.TrimPrefix(config.ReporterPk, "0x")

	nonceManager, err := noncemanagerv2.New(ctx, primaryClient, wallet)
	if err != nil {
		primaryClient.Close()
		return nil, err
	}

	return &ChainHelper{
		client:         primaryClient,
		wallet:         wallet,
		chainID:        chainID,
		delegatorUrl:   delegatorUrl,
		delegatorToken: delegatorToken,
		noncemanager:   nonceManager,
		prices:         newGasPricer(primaryClient),
		mineWait:       utils.DEFAULT_MINE_WAIT_TIME,
		pollInterval:   minePollInterval,
	}, nil
}

// parseDelegatorToken trims surrounding whitespace (e.g. a trailing newline
// from a secret file), which net/http would reject as a header value. A token
// still holding control characters fails here, naming the variable but never
// the value. Empty stays allowed: delegators without auth.
func parseDelegatorToken(raw string) (string, error) {
	token := strings.TrimSpace(raw)
	if strings.ContainsFunc(token, unicode.IsControl) {
		return "", fmt.Errorf("%s contains control characters", DelegatorToken)
	}
	return token, nil
}

func (t *ChainHelper) Close() {
	t.client.Close()
}

func (t *ChainHelper) GetSignedFromDelegator(tx *types.Transaction) (*types.Transaction, error) {
	signed, _, err := t.signFromDelegator(tx)
	return signed, err
}

// signFromDelegator is GetSignedFromDelegator plus a bounded failure reason
// (submission.Reason*) for metrics; reason is empty on success or when no
// delegator is configured.
func (t *ChainHelper) signFromDelegator(tx *types.Transaction) (*types.Transaction, string, error) {
	return t.signFromDelegatorWithin(tx, DelegatorTimeout)
}

// signFromDelegatorWithin is signFromDelegator with the request bounded by timeout.
func (t *ChainHelper) signFromDelegatorWithin(tx *types.Transaction, timeout time.Duration) (*types.Transaction, string, error) {
	if t.delegatorUrl == "" {
		// not a delegator failure: callers send direct (PathDirect)
		return nil, "", errorSentinel.ErrChainDelegatorUrlNotFound
	}

	payload, err := utils.MakePayload(tx)
	if err != nil {
		return nil, submission.ReasonRequest, err
	}

	opts := []request.RequestOption{
		request.WithEndpoint(t.delegatorUrl + DelegatorEndpoint),
		request.WithMethod("POST"),
		request.WithBody(payload),
		request.WithTimeout(timeout),
	}
	if t.delegatorToken != "" {
		opts = append(opts, request.WithHeaders(map[string]string{"Authorization": "Bearer " + t.delegatorToken}))
	}
	result, err := request.Request[signedTx](opts...)
	if err != nil {
		// debug only: fallback callers warn rate-limited
		log.Debug().Err(err).Msg("failed to request sign from delegator")
		return nil, delegatorErrorReason(err), err
	}

	if result.SignedRawTx == nil {
		return nil, submission.ReasonInvalidResponse, errorSentinel.ErrChainEmptySignedRawTx
	}
	signed, err := utils.HashToTx(*result.SignedRawTx)
	if err != nil {
		return nil, submission.ReasonInvalidResponse, err
	}
	return signed, "", nil
}

// delegatorErrorReason maps a request.Request error to a bounded reason.
func delegatorErrorReason(err error) string {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.Is(err, errorSentinel.ErrRequestStatusNotOk):
		return submission.ReasonHTTPStatus
	case errors.As(err, &syntaxErr), errors.As(err, &typeErr):
		return submission.ReasonInvalidResponse
	default:
		return submission.ReasonRequest
	}
}

func (t *ChainHelper) MakeDirectTx(ctx context.Context, contractAddressHex string, functionString string, args ...interface{}) (*types.Transaction, error) {
	lease := t.noncemanager.Acquire()
	tx, err := utils.MakeDirectTx(ctx, t.client, contractAddressHex, t.wallet, functionString, t.chainID, lease.Nonce, args...)
	if err != nil {
		// build failed, nothing sent: hand the nonce back to avoid a gap
		t.noncemanager.Release(lease)
		return nil, err
	}
	// the lease isn't ended: only the caller knows when tx is sent, so the
	// nonce manager takes it as open for its leaseMax
	return tx, nil
}

func (t *ChainHelper) Submit(ctx context.Context, tx *types.Transaction) error {
	return utils.SubmitRawTx(ctx, t.client, tx)
}

func (t *ChainHelper) MakeFeeDelegatedTx(ctx context.Context, contractAddressHex string, functionString string, nonce uint64, args ...interface{}) (*types.Transaction, error) {
	return utils.MakeFeeDelegatedTx(ctx, t.client, contractAddressHex, t.wallet, functionString, t.chainID, nonce, args...)
}

func (t *ChainHelper) ReadContract(ctx context.Context, contractAddressHex string, functionString string, args ...interface{}) (interface{}, error) {
	return utils.ReadContract(ctx, t.client, functionString, contractAddressHex, args...)
}

func (t *ChainHelper) ChainID() *big.Int {
	return t.chainID
}

func (t *ChainHelper) PublicAddress() (common.Address, error) {
	// should get the public address of next reporter yet not move the index
	result := common.Address{}

	reporterPrivateKey := t.wallet
	privateKey, err := crypto.HexToECDSA(reporterPrivateKey)
	if err != nil {
		return result, err
	}
	publicKey := privateKey.Public()
	publicKeyECDSA, ok := publicKey.(*ecdsa.PublicKey)
	if !ok {
		return result, errorSentinel.ErrChainPubKeyToECDSAFail
	}
	result = crypto.PubkeyToAddress(*publicKeyECDSA)
	return result, nil
}

func (t *ChainHelper) PublicAddressString() (string, error) {
	address, err := t.PublicAddress()
	if err != nil {
		return "", err
	}

	return address.Hex(), nil
}

func (t *ChainHelper) SubmitDelegatedFallbackDirect(ctx context.Context, contractAddress, functionString string, args ...interface{}) error {
	return t.submitDelegatedFallbackDirect(ctx, submission.PurposeSubmit, contractAddress, functionString, args...)
}

// buildClient is the client one tx is built with: it times the gas price
// lookup, and skips the gas estimate for submissions. That is an RPC call while
// the prices age, and DEFAULT_GAS_LIMIT, which fits a full batch
// (TestFullBatchFitsGasLimit in pkg/reporter), was used anyway.
type buildClient struct {
	utils.ClientInterface
	purpose      string
	gasPriceTook time.Duration
	// price, if set, answers SuggestGasPrice without a lookup
	price *big.Int
}

func (c *buildClient) SuggestGasPrice(ctx context.Context) (*big.Int, error) {
	if price := c.price; price != nil {
		return price, nil
	}
	start := time.Now()
	price, err := c.ClientInterface.SuggestGasPrice(ctx)
	c.gasPriceTook = time.Since(start)
	submission.ObserveStep(c.purpose, submission.StepGasPrice, c.gasPriceTook)
	return price, err
}

func (c *buildClient) EstimateGas(ctx context.Context, msg kaia.CallMsg) (uint64, error) {
	if c.purpose == submission.PurposeSubmit {
		return utils.DEFAULT_GAS_LIMIT, nil
	}
	return c.ClientInterface.EstimateGas(ctx, msg)
}

// observeBuild records the build begun at start, without its gas price lookup.
func (c *buildClient) observeBuild(start time.Time) {
	submission.ObserveStep(c.purpose, submission.StepBuild, time.Since(start)-c.gasPriceTook)
}

type oldestPriceKey struct{}

// WithOldestPrice attaches the time of the oldest price in a submission to
// ctx, so its age when the tx is sent is measured.
func WithOldestPrice(ctx context.Context, at time.Time) context.Context {
	return context.WithValue(ctx, oldestPriceKey{}, at)
}

// OldestPrice returns the time attached by WithOldestPrice.
func OldestPrice(ctx context.Context) (time.Time, bool) {
	at, ok := ctx.Value(oldestPriceKey{}).(time.Time)
	return at, ok
}

type priceCountKey struct{}

// WithPriceCount attaches the number of prices in a submission to ctx, so the
// ones the contract skipped are counted once it is mined. Without it (signer
// rotation) nothing is.
func WithPriceCount(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, priceCountKey{}, n)
}

// PriceCount returns the number attached by WithPriceCount.
func PriceCount(ctx context.Context) (int, bool) {
	n, ok := ctx.Value(priceCountKey{}).(int)
	return n, ok
}

// skippedWarnMin is how many prices of one tx must be skipped to log it. A
// single one is normal: a deviation submission just updated the same feed.
const skippedWarnMin = 10

// recordPrices counts the accepted and skipped prices of a mined, successful
// submission. The contract skips a price without failing the tx; each accepted
// one leaves a FeedUpdated log in receipt.
func recordPrices(ctx context.Context, receipt *types.Receipt) {
	total, ok := PriceCount(ctx)
	if !ok {
		return
	}
	accepted := 0
	for _, l := range receipt.Logs {
		if len(l.Topics) > 0 && l.Topics[0] == utils.FeedUpdatedTopic {
			accepted++
		}
	}
	accepted = min(accepted, total) // a counter can't go down
	skipped := total - accepted
	submission.RecordPrices(accepted, skipped)
	if skipped < skippedWarnMin {
		return
	}
	event := log.Warn().Str("Player", "ChainHelper").Str("tx", receipt.TxHash.String()).Int("skipped", skipped).Int("total", total)
	if at, ok := OldestPrice(ctx); ok {
		// now, not when mined: a bit more, or seconds more after a timeout
		event = event.Dur("oldestPriceAgeMs", time.Since(at))
	}
	event.Msg("submission mined, but the contract skipped prices")
}

// submitDelegatedFallbackDirect sends a fee-delegated tx, or a direct tx paid
// by t's key when the delegator is unset or fails. Each attempt is counted by
// path and purpose once the path is known (before build/broadcast), and by
// result once it ends; a delegator failure is counted and warned (rate-limited).
func (t *ChainHelper) submitDelegatedFallbackDirect(ctx context.Context, purpose, contractAddress, functionString string, args ...interface{}) (err error) {
	defer func() { submission.RecordResult(purpose, err) }()

	// Look up the gas price before taking a nonce: txs with later nonces wait
	// for this one, also while a lookup is slow, or if it fails.
	build := &buildClient{ClientInterface: t.client, purpose: purpose}
	suggested, err := build.SuggestGasPrice(ctx)
	if err != nil {
		return err
	}
	build.price, build.gasPriceTook = suggested, 0 // not part of the build
	// Gas price tracking (#3122) is for fee-delegated txs only: the fee
	// payer pays. A direct tx, paid by the sending key (funded for occasional
	// fallbacks), keeps the suggested price and is not replaced.
	if t.delegatorUrl != "" {
		start := time.Now()
		build.price = t.prices.initialPrice(ctx, suggested)
		submission.ObserveStep(purpose, submission.StepMarketPrice, time.Since(start))
	}

	start := time.Now()
	lease := t.noncemanager.Acquire()
	defer t.noncemanager.End(lease)
	submission.ObserveStep(purpose, submission.StepNonce, time.Since(start))
	nonce := lease.Nonce
	log.Debug().Uint64("nonce", nonce).Msg("nonce")

	// Release the nonce on errors before the send (nothing sent; the delegator
	// only signs) and if the node refused the tx (nonceUnused). Other send
	// errors are ambiguous (the tx may be in the txpool, or the node rejected
	// the nonce as too low), so keep them as is.
	start = time.Now()
	tx, err := utils.MakeFeeDelegatedTx(ctx, build, contractAddress, t.wallet, functionString, t.chainID, nonce, args...)
	build.observeBuild(start)
	if err != nil {
		t.noncemanager.Release(lease)
		return err
	}

	start = time.Now()
	signed, path := t.signOrFallback(tx, purpose)
	if path != submission.PathDirect { // no delegator asked
		submission.ObserveStep(purpose, submission.StepSign, time.Since(start))
	}
	submission.RecordSubmission(path, purpose)
	if signed == nil {
		build.price = suggested
		start = time.Now()
		signed, err = utils.MakeDirectTx(ctx, build, contractAddress, t.wallet, functionString, t.chainID, nonce, args...)
		build.observeBuild(start)
		if err != nil {
			t.noncemanager.Release(lease)
			return err
		}
	}

	// the same fee-delegated tx at another gas price, if the delegator signs
	// it within the time left; else errNoReplacement ends replacing
	var reprice func(context.Context, *big.Int) (*types.Transaction, error)
	if path == submission.PathDelegated {
		reprice = func(waitCtx context.Context, price *big.Int) (*types.Transaction, error) {
			fd, err := utils.WithGasPrice(tx, price, t.wallet, t.chainID)
			if err != nil {
				return nil, err
			}
			timeout := DelegatorTimeout
			if deadline, ok := waitCtx.Deadline(); ok {
				timeout = min(timeout, time.Until(deadline))
			}
			if timeout <= 0 {
				return nil, errNoReplacement
			}
			signed, reason, err := t.signFromDelegatorWithin(fd, timeout)
			if err != nil {
				submission.RecordDelegatorError(reason, purpose)
				log.Warn().Err(err).Str("Player", "ChainHelper").Str("reason", reason).Msg("delegator failed to sign replacement tx, not replacing")
				return nil, errNoReplacement
			}
			return signed, nil
		}
	}

	if t.beforeSend != nil {
		t.beforeSend()
	}
	if at, ok := OldestPrice(ctx); ok {
		submission.ObservePriceAge(time.Since(at))
	}
	err = t.sendAndWait(ctx, purpose, signed, reprice)
	// a node's error is returned for the first send only, never for a
	// replacement: no version of the tx is in the txpool
	if err != nil && nonceUnused(err) {
		t.noncemanager.Release(lease)
	}
	return err
}

// nonceRejections are kaia txpool errors, besides txpoolRejections, for a tx
// the node did not accept.
var nonceRejections = []string{
	"invalid gas price. it must be set to value greater than or equal to basefee",
	"invalid fee payer",
	"txpool is full",
}

// nonceUnused reports whether err, from sending a tx, means the node did not
// accept it, so its nonce can be used again. Anything else may have left the
// tx in the txpool (e.g. a timeout) or means the nonce is used ("nonce too
// low", same nonce in the txpool, "known transaction").
func nonceUnused(err error) bool {
	msg := strings.ToLower(err.Error())
	return txpoolRejected(err) || slices.ContainsFunc(nonceRejections, func(r string) bool { return strings.Contains(msg, r) })
}

// checkTimedOut refines err, the result of sending tx, if tx was accepted but
// not mined in time: nil or ErrChainTransactionFail if it has been mined since,
// ErrChainTransactionUnconfirmed if the node still knows its nonce as used.
// Then tx is only slow, and resetting the nonce pool can't help: an outdated
// answer from the node would hand out used nonces.
//
// Otherwise err stays, which makes the reporter reset the pool: tx may be lost,
// with every later one waiting behind the gap. So it does when a tx stays
// unmined for unconfirmedMax: the node asked may hold one the others never got.
//
// replaced are earlier versions of tx (same nonce, lower gas price): any of
// them may have been mined instead.
func (t *ChainHelper) checkTimedOut(ctx context.Context, tx *types.Transaction, err error, replaced ...common.Hash) error {
	if !errors.Is(err, errorSentinel.ErrChainMineTimeout) {
		return err
	}

	if receipt := t.minedReceipt(ctx, append([]common.Hash{tx.Hash()}, replaced...)...); receipt != nil {
		if receipt.Status != types.ReceiptStatusSuccessful {
			log.Error().Str("Player", "ChainHelper").Str("tx", tx.Hash().String()).Msg("tx failed")
			return errorSentinel.ErrChainTransactionFail
		}
		recordPrices(ctx, receipt)
		return nil
	}

	nonceCtx, cancel := context.WithTimeout(ctx, timedOutLookupTimeout)
	defer cancel()
	next, nErr := utils.GetNonceFromPk(nonceCtx, t.wallet, t.client)
	if nErr != nil {
		log.Warn().Str("Player", "ChainHelper").Err(nErr).Msg("failed to look up nonce of timed out tx")
		return err
	}
	if next <= tx.Nonce() || t.unconfirmedTooLong(ctx, tx.Hash(), time.Now(), replaced...) {
		return err
	}
	return errorSentinel.ErrChainTransactionUnconfirmed
}

// minedReceipt returns the receipt of the first of hashes mined, nil if none
// is mined or known.
// The lookups run at once, so a slow one doesn't skip or delay the rest.
func (t *ChainHelper) minedReceipt(ctx context.Context, hashes ...common.Hash) *types.Receipt {
	return t.anyReceipt(ctx, hashes)
}

func (t *ChainHelper) receiptWithin(ctx context.Context, hash common.Hash, timeout time.Duration) *types.Receipt {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	receipt, err := t.client.TransactionReceipt(ctx, hash)
	if err != nil {
		return nil
	}
	return receipt
}

// unconfirmedTooLong records that hash (and replaced, earlier versions of the
// same tx) is unconfirmed at now, and reports
// whether the tx watched since an earlier call is still not mined after
// unconfirmedMax. Then hash is watched next, so concurrent callers get true
// only once.
func (t *ChainHelper) unconfirmedTooLong(ctx context.Context, hash common.Hash, now time.Time, replaced ...common.Hash) bool {
	t.unconfirmedMu.Lock()
	defer t.unconfirmedMu.Unlock()
	if !t.unconfirmedSince.IsZero() && now.Sub(t.unconfirmedSince) <= unconfirmedMax {
		return false
	}
	tooLong := !t.unconfirmedSince.IsZero() && t.minedReceipt(ctx, t.unconfirmedTxs...) == nil
	t.unconfirmedTxs, t.unconfirmedSince = append([]common.Hash{hash}, replaced...), now
	return tooLong
}

// signOrFallback asks the delegator to sign tx. It returns the signed tx and
// PathDelegated, or nil and the direct path to fall back on: PathDirect when no
// delegator is configured, else PathDirectFallback after counting and warning
// about the delegator error.
func (t *ChainHelper) signOrFallback(tx *types.Transaction, purpose string) (*types.Transaction, string) {
	if t.delegatorUrl == "" {
		return nil, submission.PathDirect
	}
	signed, reason, err := t.signFromDelegator(tx)
	if err == nil {
		return signed, submission.PathDelegated
	}
	submission.RecordDelegatorError(reason, purpose)
	fallbackWarner.warn(reason, purpose, err)
	return nil, submission.PathDirectFallback
}

func (t *ChainHelper) SubmitDirect(ctx context.Context, contractAddress, functionString string, args ...interface{}) error {
	tx, err := t.MakeDirectTx(ctx, contractAddress, functionString, args...)
	if err != nil {
		return err
	}

	return utils.SubmitRawTx(ctx, t.client, tx)
}

func (t *ChainHelper) FlushNoncePool(ctx context.Context) error {
	return t.noncemanager.Reset(ctx)
}
