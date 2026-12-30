package websocketchainreader

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/chain/eth_client"
	"bisonai.com/orakl/node/pkg/chain/rpcdial"
	"bisonai.com/orakl/node/pkg/chain/utils"
	"github.com/kaiachain/kaia"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/rs/zerolog/log"
)

const (
	// redialInterval spaces out redials: the chain's feeds share one client and
	// retry on their own schedules.
	redialInterval = 5 * time.Second

	// Mainnet ids. An unreachable chain is registered under its id here, which
	// is what DEX feed definitions use.
	ethereumChainId = "1"
	kaiaChainId     = "8217"
	bscChainId      = "56"
	polygonChainId  = "137"
	baseChainId     = "8453"
	arbitrumChainId = "42161"
)

// dialTimeout bounds one dial, chain id check included. Variable for tests.
var dialTimeout = 10 * time.Second

var (
	errClientClosed = errors.New("chain client closed")
	errUrlScheme    = errors.New("websocket url must start with ws:// or wss://")
	errRpcUrl       = errors.New("rpc url must be a valid ws://, wss://, http:// or https:// url")
	errUrlParse     = errors.New("websocket url: cannot be parsed")
)

type dialFunc func(ctx context.Context) (utils.ClientInterface, error)

// chainDialer dials a client and also returns the id of the chain it serves.
type chainDialer func(ctx context.Context) (utils.ClientInterface, string, error)

// connectChain dials a chain with dial. An unreachable endpoint must not fail
// New, which would take down the DEX feeds of every chain: it is logged, and
// the returned client dials again (with redial) when used, so the chain's feeds
// (which retry) start by themselves once the endpoint is back.
//
// On a fetcher refresh this can replace a working connection with one that is
// still redialing: that chain's feeds then pause until a redial works, while
// failing New would have dropped the refresh for every chain.
func connectChain(name string, dial, redial dialFunc) utils.ClientInterface {
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	defer cancel()
	c, err := dial(ctx)
	if err == nil {
		return c
	}
	log.Error().Err(err).Str("Player", "ChainReader").Str("chain", name).
		Msg("chain unreachable, its DEX feeds start once it can be dialed")
	return &redialClient{name: name, dial: redial, lastDial: time.Now(), lastErr: err}
}

// connectRequired dials a chain whose URL must be set, and returns the id to
// register it under: the one the endpoint reports, or mainnetChainId while it
// is unreachable. A later redial then only accepts a mainnet endpoint, so
// feeds defined with a testnet chain id fail permanently, until a refresh, if
// that endpoint was down at setup.
func connectRequired(name, mainnetChainId string, dial chainDialer) (utils.ClientInterface, string) {
	chainId := mainnetChainId
	c := connectChain(name, func(ctx context.Context) (utils.ClientInterface, error) {
		c, id, err := dial(ctx)
		if err == nil {
			chainId = id
		}
		return c, err
	}, wantChain(dial, mainnetChainId))
	return c, chainId
}

// dialEth dials a Base or Arbitrum endpoint and checks that it serves chain
// wantChainId, the id the chain is registered under.
func dialEth(rawurl, wantChainId string) dialFunc {
	dial := wantChain(dialEvm(rawurl), wantChainId)
	return func(ctx context.Context) (utils.ClientInterface, error) {
		// other schemes cannot subscribe, and their errors quote the URL
		if !strings.HasPrefix(rawurl, "wss://") && !strings.HasPrefix(rawurl, "ws://") {
			return nil, errUrlScheme
		}
		return dial(ctx)
	}
}

func wantChain(dial chainDialer, wantChainId string) dialFunc {
	return func(ctx context.Context) (utils.ClientInterface, error) {
		c, chainId, err := dial(ctx)
		if err != nil {
			return nil, err
		}
		if chainId != wantChainId {
			c.Close()
			return nil, fmt.Errorf("unexpected chain id %s, want %s", chainId, wantChainId)
		}
		return c, nil
	}
}

func dialEvm(rawurl string) chainDialer {
	return func(ctx context.Context) (utils.ClientInterface, string, error) {
		if err := checkRpcUrl(rawurl); err != nil {
			return nil, "", err
		}
		c, err := eth_client.DialContext(ctx, rawurl)
		if err != nil {
			return nil, "", hideUrl(err)
		}
		return withChainId(ctx, c)
	}
}

func dialKaia(rawurl string) chainDialer {
	return func(ctx context.Context) (utils.ClientInterface, string, error) {
		if err := checkRpcUrl(rawurl); err != nil {
			return nil, "", err
		}
		c, err := rpcdial.DialClient(ctx, rawurl)
		if err != nil {
			return nil, "", hideUrl(err)
		}
		return withChainId(ctx, c)
	}
}

// checkRpcUrl rejects what the rpc libraries would dial as an IPC path (no
// scheme) or cannot dial: their errors quote the URL, which may hold an API key.
func checkRpcUrl(rawurl string) error {
	// url.Parse lowercases the scheme, as the rpc libraries see it
	if u, err := url.Parse(rawurl); err == nil {
		switch u.Scheme {
		case "ws", "wss", "http", "https":
			return nil
		}
	}
	return errRpcUrl
}

type chainIdClient interface {
	utils.ClientInterface
	ChainID(ctx context.Context) (*big.Int, error)
}

// withChainId asks c for its chain id, closing it if that fails.
func withChainId(ctx context.Context, c chainIdClient) (utils.ClientInterface, string, error) {
	chainId, err := c.ChainID(ctx)
	if err != nil {
		c.Close()
		return nil, "", hideUrl(err)
	}
	return c, chainId.String(), nil
}

// hideUrl drops the URL that url.Error quotes: it may hold an API key.
func hideUrl(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		// a parse error quotes parts of the URL in its cause too
		if urlErr.Op == "parse" {
			return errUrlParse
		}
		return fmt.Errorf("websocket url: %w", urlErr.Err)
	}
	return err
}

// redialClient is a client whose first dial failed. It dials on use, at most
// once per redialInterval, and then delegates; the connected client
// reconnects by itself.
type redialClient struct {
	name string
	dial dialFunc

	mu       sync.Mutex // not held while dialing, so Close never waits for a dial
	client   utils.ClientInterface
	dialing  bool
	lastDial time.Time
	lastErr  error
	closed   bool
}

func (r *redialClient) get(ctx context.Context) (utils.ClientInterface, error) {
	if c, err := r.connectedOrStartDial(ctx); c != nil || err != nil {
		return c, err
	}

	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	c, err := r.dial(dialCtx)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.dialing = false
	r.lastDial = time.Now()
	if err != nil {
		r.lastErr = err
		return nil, fmt.Errorf("%s not connected: %w", r.name, err)
	}
	if r.closed {
		c.Close()
		return nil, errClientClosed
	}
	log.Info().Str("Player", "ChainReader").Str("chain", r.name).Msg("chain connected")
	r.client = c
	return c, nil
}

// connectedOrStartDial returns the connected client, an error when the caller
// must not dial now, or neither when the caller has to dial.
func (r *redialClient) connectedOrStartDial(ctx context.Context) (utils.ClientInterface, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, errClientClosed
	}
	if r.client != nil {
		return r.client, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.dialing || time.Since(r.lastDial) < redialInterval {
		return nil, fmt.Errorf("%s not connected: %w", r.name, r.lastErr)
	}
	r.dialing = true
	return nil, nil
}

func (r *redialClient) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	if r.client != nil {
		r.client.Close()
	}
}

// call runs fn on the connected client.
func call[T any](ctx context.Context, r *redialClient, fn func(utils.ClientInterface) (T, error)) (T, error) {
	c, err := r.get(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	return fn(c)
}

func (r *redialClient) PendingNonceAt(ctx context.Context, account common.Address) (uint64, error) {
	return call(ctx, r, func(c utils.ClientInterface) (uint64, error) { return c.PendingNonceAt(ctx, account) })
}

func (r *redialClient) SuggestGasPrice(ctx context.Context) (*big.Int, error) {
	return call(ctx, r, func(c utils.ClientInterface) (*big.Int, error) { return c.SuggestGasPrice(ctx) })
}

func (r *redialClient) EstimateGas(ctx context.Context, msg kaia.CallMsg) (uint64, error) {
	return call(ctx, r, func(c utils.ClientInterface) (uint64, error) { return c.EstimateGas(ctx, msg) })
}

func (r *redialClient) SendTransaction(ctx context.Context, tx *types.Transaction) error {
	c, err := r.get(ctx)
	if err != nil {
		return err
	}
	return c.SendTransaction(ctx, tx)
}

func (r *redialClient) CallContract(ctx context.Context, msg kaia.CallMsg, blockNumber *big.Int) ([]byte, error) {
	return call(ctx, r, func(c utils.ClientInterface) ([]byte, error) { return c.CallContract(ctx, msg, blockNumber) })
}

func (r *redialClient) NetworkID(ctx context.Context) (*big.Int, error) {
	return call(ctx, r, func(c utils.ClientInterface) (*big.Int, error) { return c.NetworkID(ctx) })
}

func (r *redialClient) CodeAt(ctx context.Context, account common.Address, blockNumber *big.Int) ([]byte, error) {
	return call(ctx, r, func(c utils.ClientInterface) ([]byte, error) { return c.CodeAt(ctx, account, blockNumber) })
}

func (r *redialClient) TransactionReceipt(ctx context.Context, txHash common.Hash) (*types.Receipt, error) {
	return call(ctx, r, func(c utils.ClientInterface) (*types.Receipt, error) { return c.TransactionReceipt(ctx, txHash) })
}

func (r *redialClient) BlockNumber(ctx context.Context) (*big.Int, error) {
	return call(ctx, r, func(c utils.ClientInterface) (*big.Int, error) { return c.BlockNumber(ctx) })
}

func (r *redialClient) SubscribeFilterLogs(ctx context.Context, q kaia.FilterQuery, ch chan<- types.Log) (kaia.Subscription, error) {
	return call(ctx, r, func(c utils.ClientInterface) (kaia.Subscription, error) { return c.SubscribeFilterLogs(ctx, q, ch) })
}

func (r *redialClient) SubscribeNewHead(ctx context.Context, ch chan<- *types.Header) (kaia.Subscription, error) {
	return call(ctx, r, func(c utils.ClientInterface) (kaia.Subscription, error) { return c.SubscribeNewHead(ctx, ch) })
}
