package helper

import (
	"context"
	"crypto/ecdsa"
	"math/big"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/chain/eth_client"
	"bisonai.com/orakl/node/pkg/chain/noncemanagerv2"
	"bisonai.com/orakl/node/pkg/chain/rpcdial"
	"bisonai.com/orakl/node/pkg/chain/utils"
	"github.com/kaiachain/kaia/client"
	"github.com/kaiachain/kaia/common"
)

type ChainHelper struct {
	client       utils.ClientInterface
	wallet       string
	chainID      *big.Int
	delegatorUrl string
	// delegatorToken is sent as a bearer token when set
	delegatorToken string
	noncemanager   *noncemanagerv2.NonceManagerV2
	// beforeSend, when set, is called right before submitDelegatedFallbackDirect
	// sends the signed tx (signer rotation uses it to tell "not sent" errors apart)
	beforeSend func()

	// tx not mined in time that is watched, and since when (unconfirmedTooLong)
	unconfirmedMu    sync.Mutex
	unconfirmedTxs   []common.Hash // all versions (same nonce)
	unconfirmedSince time.Time

	// gas price tracking and replacement of outbid txs (#3122)
	prices       *gasPricer
	mineWait     time.Duration // how long a sent tx may take to be mined
	pollInterval time.Duration // how often a sent tx is checked
}

type ChainHelperConfig struct {
	ProviderUrl               string
	ReporterPk                string
	BlockchainType            BlockchainType
	UseAdditionalProviderUrls bool
}

type ChainHelperOption func(*ChainHelperConfig)

func WithProviderUrl(url string) ChainHelperOption {
	return func(c *ChainHelperConfig) {
		c.ProviderUrl = url
	}
}

func WithReporterPk(pk string) ChainHelperOption {
	return func(c *ChainHelperConfig) {
		c.ReporterPk = pk
	}
}

func WithBlockchainType(t BlockchainType) ChainHelperOption {
	return func(c *ChainHelperConfig) {
		c.BlockchainType = t
	}
}

// Signer owns the node's global-aggregate signing key and keeps it reconciled with the
// on-chain SubmissionProxy oracle whitelist. The on-chain whitelist — never local state — is
// the authority on which key may sign; see reconcile/rotate in signer.go (issue #2516).
type Signer struct {
	PK    *ecdsa.PrivateKey
	chain oracleChain // on-chain oracle reads/writes (injectable for tests)
	store signerStore // durable keyring (injectable for tests)

	// mu guards the fast sign-path fields below.
	mu               sync.RWMutex
	activeAddr       common.Address // address of PK
	cachedExpiration time.Time      // on-chain expirationTime of activeAddr (authoritative sign-gate input)
	lastConfirmedAt  time.Time      // last time activeAddr was positively confirmed whitelisted on-chain
	usable           bool           // false => refuse to sign (fail loud) instead of signing with a stale key
	rotating         bool           // true while a rotation is in flight => refuse to sign

	rotateMu sync.Mutex // serializes reconcile+rotate within this process (TryLock)

	staticMode         bool // WithSignerPk: fixed key, no reconcile/rotation/confirmation gate
	bootstrapPk        string
	renewThreshold     time.Duration
	livenessInterval   time.Duration
	skewMargin         time.Duration
	confirmationTTL    time.Duration // refuse to sign if activeAddr has not been confirmed whitelisted within this window
	verifyPollInterval time.Duration // rotation on-chain confirmation poll cadence
	verifyPollMax      int           // rotation on-chain confirmation poll attempts

	// Failed-rotation retry backoff (issue #2965). rotationFailures/nextRotationAt/rotationForced are guarded by mu.
	rotationFailures    int              // consecutive failed rotation attempts
	nextRotationAt      time.Time        // no rotation attempt before this time
	rotationForced      bool             // operator asked to retry now; cleared when an attempt starts
	rotationForceSeq    uint64           // bumped per operator force, so one call never clears another's
	rotationBackoffBase time.Duration    // retry delay after the first failure; doubles per failure
	rotationBackoffMax  time.Duration    // retry delay cap
	now                 func() time.Time // clock for the rotation backoff (nil = time.Now)
}

type signedTx struct {
	SignedRawTx *string `json:"signedRawTx" db:"signedRawTx"`
}

type BlockchainType int

const (
	Kaia BlockchainType = iota
	Ethereum
)

var dialFuncs = map[BlockchainType]func(url string) (utils.ClientInterface, error){
	Kaia: func(rawurl string) (utils.ClientInterface, error) {
		// Dial over a GetBody-setting transport so a benign HTTP/2 GOAWAY is a
		// transparent retry rather than a hard failure (issue #2535).
		c, err := rpcdial.DialContext(context.Background(), rawurl)
		if err != nil {
			return nil, err
		}
		return &kaiaClient{Client: client.NewClient(c), rpc: c}, nil
	},
	Ethereum: func(rawurl string) (utils.ClientInterface, error) {
		return eth_client.Dial(rawurl)
	},
}

const (
	DelegatorEndpoint = "/api/v1/sign/v2"

	EnvDelegatorUrl = "DELEGATOR_URL"
	// DelegatorToken is the delegator bearer token (env).
	DelegatorToken  = "DELEGATOR_TOKEN"
	KaiaProviderUrl = "KAIA_PROVIDER_URL"
	KaiaReporterPk  = "KAIA_REPORTER_PK"
	SignerPk        = "SIGNER_PK"
	EthProviderUrl  = "ETH_PROVIDER_URL"
	EthReporterPk   = "ETH_REPORTER_PK"

	DelegatorTimeout = 10 * time.Second
	// timedOutLookupTimeout bounds each lookup after a tx was not mined in time
	timedOutLookupTimeout = 3 * time.Second
	// unconfirmedMax is how long a tx may stay unmined before the nonce pool
	// is reset although its nonce is used
	unconfirmedMax = 30 * time.Second

	DefaultSignerRenewInterval  = 12 * time.Hour
	DefaultSignerRenewThreshold = 7 * 24 * time.Hour
	SignerDetailFuncSignature   = "whitelist(address) returns ((uint256, uint256))"
	UpdateSignerFuncSignature   = "updateOracle(address) returns (uint256)"
	GetAllOraclesFuncSignature  = "getAllOracles() public view returns (address[] memory)"

	// Crash-safe rotation / reconciliation tunables (issue #2516).
	DefaultSignerLivenessInterval = 30 * time.Second // how often the active key's on-chain status is re-checked
	DefaultSignerSkewMargin       = 90 * time.Second // refuse to sign this long before the cached expiration
	signerVerifyPollInterval      = 3 * time.Second  // poll cadence when confirming a rotation on-chain
	signerVerifyPollMax           = 20               // ~60s budget to observe the updateOracle result

	// Retry backoff after a failed rotation (issue #2965): 5m, 10m, 20m, 40m, then every 1h.
	DefaultSignerRotationBackoffBase = 5 * time.Minute
	DefaultSignerRotationBackoffMax  = time.Hour
)
