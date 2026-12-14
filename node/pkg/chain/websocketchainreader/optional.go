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
	"bisonai.com/orakl/node/pkg/chain/utils"
	"github.com/kaiachain/kaia"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/common"
	"github.com/rs/zerolog/log"
)

const (
	optionalDialTimeout = 10 * time.Second
	// optionalRedialInterval spaces out redials: the chain's feeds share one
	// client and retry on their own schedules.
	optionalRedialInterval = 5 * time.Second

	baseChainId     = "8453"
	arbitrumChainId = "42161"
)

var (
	errOptionalClientClosed = errors.New("optional chain client closed")
	errOptionalUrlScheme    = errors.New("websocket url must start with ws:// or wss://")
)

type dialFunc func(ctx context.Context) (utils.ClientInterface, error)

// connectOptional dials an optional chain (Base, Arbitrum). An unreachable
// endpoint must not fail New, which would take down the DEX feeds of every
// chain: it is logged, and the returned client dials again when used, so the
// chain's feeds (which retry) start by themselves once the endpoint is back.
//
// On a fetcher refresh this can replace a working connection with one that is
// still redialing: that chain's feeds then pause until a redial works, while
// failing New would have dropped the refresh for every chain.
func connectOptional(name string, dial dialFunc) utils.ClientInterface {
	ctx, cancel := context.WithTimeout(context.Background(), optionalDialTimeout)
	defer cancel()
	c, err := dial(ctx)
	if err == nil {
		return c
	}
	log.Error().Err(err).Str("Player", "ChainReader").Str("chain", name).
		Msg("optional chain unreachable, its DEX feeds start once it can be dialed")
	return &redialClient{name: name, dial: dial, lastDial: time.Now(), lastErr: err}
}

// dialEth dials rawurl and checks that it serves chain wantChainId, the id the
// chain is registered under.
func dialEth(rawurl, wantChainId string) dialFunc {
	return func(ctx context.Context) (utils.ClientInterface, error) {
		// other schemes cannot subscribe, and their errors quote the URL
		if !strings.HasPrefix(rawurl, "wss://") && !strings.HasPrefix(rawurl, "ws://") {
			return nil, errOptionalUrlScheme
		}
		c, err := eth_client.DialContext(ctx, rawurl)
		if err != nil {
			return nil, hideUrl(err)
		}
		chainId, err := c.ChainID(ctx)
		if err == nil && chainId.String() != wantChainId {
			err = fmt.Errorf("unexpected chain id %s, want %s", chainId, wantChainId)
		}
		if err != nil {
			c.Close()
			return nil, hideUrl(err)
		}
		return c, nil
	}
}

// hideUrl drops the URL that url.Error quotes: it may hold an API key.
func hideUrl(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("websocket url: %w", urlErr.Err)
	}
	return err
}

// redialClient is a client whose first dial failed. It dials on use, at most
// once per optionalRedialInterval, and then delegates; the connected client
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

	dialCtx, cancel := context.WithTimeout(ctx, optionalDialTimeout)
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
		return nil, errOptionalClientClosed
	}
	log.Info().Str("Player", "ChainReader").Str("chain", r.name).Msg("optional chain connected")
	r.client = c
	return c, nil
}

// connectedOrStartDial returns the connected client, an error when the caller
// must not dial now, or neither when the caller has to dial.
func (r *redialClient) connectedOrStartDial(ctx context.Context) (utils.ClientInterface, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, errOptionalClientClosed
	}
	if r.client != nil {
		return r.client, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.dialing || time.Since(r.lastDial) < optionalRedialInterval {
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
