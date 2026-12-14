package websocketchainreader

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/url"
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

	baseMainnetChainId     = "8453"
	arbitrumMainnetChainId = "42161"
)

var errOptionalClientClosed = errors.New("optional chain client closed")

type dialFunc func(ctx context.Context) (utils.ClientInterface, string, error)

// connectOptional dials an optional chain (Base, Arbitrum) and returns its
// client and chain id. An unreachable endpoint must not fail New, which would
// take down the DEX feeds of every chain: it is logged, and the returned
// client dials again when used, so the chain's feeds (which retry) start by
// themselves once the endpoint is back.
func connectOptional(name, expectedChainId string, dial dialFunc) (utils.ClientInterface, string) {
	ctx, cancel := context.WithTimeout(context.Background(), optionalDialTimeout)
	defer cancel()
	c, chainId, err := dial(ctx)
	if err == nil {
		return c, chainId
	}
	log.Error().Err(err).Str("Player", "ChainReader").Str("chain", name).
		Msg("optional chain unreachable, its DEX feeds start once it can be dialed")
	return &redialClient{
		name:     name,
		chainId:  expectedChainId,
		dial:     dial,
		lastDial: time.Now(),
		lastErr:  err,
	}, expectedChainId
}

// dialEth dials rawurl and reads its chain id.
func dialEth(rawurl string) dialFunc {
	return func(ctx context.Context) (utils.ClientInterface, string, error) {
		c, err := eth_client.DialContext(ctx, rawurl)
		if err != nil {
			// url.Error quotes the URL, which may hold an API key
			var urlErr *url.Error
			if errors.As(err, &urlErr) {
				err = fmt.Errorf("invalid websocket url: %w", urlErr.Err)
			}
			return nil, "", err
		}
		chainId, err := c.ChainID(ctx)
		if err != nil {
			c.Close()
			return nil, "", err
		}
		return c, chainId.String(), nil
	}
}

// redialClient is a client whose first dial failed. It dials on use, at most
// once per optionalRedialInterval, and then delegates; the connected client
// reconnects by itself.
type redialClient struct {
	name    string
	chainId string
	dial    dialFunc

	mu       sync.Mutex
	client   utils.ClientInterface
	lastDial time.Time
	lastErr  error
	closed   bool
}

func (r *redialClient) get(ctx context.Context) (utils.ClientInterface, error) {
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
	if time.Since(r.lastDial) < optionalRedialInterval {
		return nil, fmt.Errorf("%s not connected: %w", r.name, r.lastErr)
	}

	dialCtx, cancel := context.WithTimeout(ctx, optionalDialTimeout)
	defer cancel()
	c, chainId, err := r.dial(dialCtx)
	if err == nil && chainId != r.chainId {
		c.Close()
		err = fmt.Errorf("unexpected chain id %s, want %s", chainId, r.chainId)
	}
	r.lastDial = time.Now()
	if err != nil {
		r.lastErr = err
		return nil, fmt.Errorf("%s not connected: %w", r.name, err)
	}
	log.Info().Str("Player", "ChainReader").Str("chain", r.name).Msg("optional chain connected")
	r.client = c
	return c, nil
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
