package websocketchainreader

import (
	"context"
	"errors"
	"math/big"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/chain/eth_client"
	"bisonai.com/orakl/node/pkg/chain/utils"
	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/metrics"
	"github.com/kaiachain/kaia"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/kaiachain/kaia/client"
	"github.com/kaiachain/kaia/common"
	"github.com/rs/zerolog/log"
)

// New dials the chain endpoints. A URL that is not set is an error for Ethereum,
// Kaia, BSC and Polygon; an unreachable endpoint never is, see connectChain.
func New(opts ...ChainReaderOption) (*ChainReader, error) {
	config := &ChainReaderConfig{
		RetryInterval: 1 * time.Second,
	}
	for _, opt := range opts {
		opt(config)
	}

	if config.EthWebsocketUrl == "" || config.KaiaWebsocketUrl == "" || config.BSCWebsocketUrl == "" || config.PolygonWebsocketUrl == "" {
		log.Error().Msg("EthWebsocketUrl, KaiaWebsocketUrl, BSCWebsocketUrl, and PolygonWebsocketUrl must be set")
		return nil, errorSentinel.ErrChainWebsocketUrlNotProvided
	}

	// Dialed concurrently, so that several hanging endpoints delay New by one
	// dialTimeout, not by their sum.
	var (
		wg                                              sync.WaitGroup
		ethClient, kaiaClient, bscClient, polygonClient utils.ClientInterface
		baseClient, arbitrumClient                      utils.ClientInterface
		ethId, kaiaId, bscId, polygonId                 string
	)
	wg.Add(4)
	go func() {
		defer wg.Done()
		ethClient, ethId = connectRequired("ethereum", ethereumChainId, dialEvm(config.EthWebsocketUrl))
	}()
	go func() {
		defer wg.Done()
		kaiaClient, kaiaId = connectRequired("kaia", kaiaChainId, dialKaia(config.KaiaWebsocketUrl))
	}()
	go func() {
		defer wg.Done()
		bscClient, bscId = connectRequired("bsc", bscChainId, dialEvm(config.BSCWebsocketUrl))
	}()
	go func() {
		defer wg.Done()
		polygonClient, polygonId = connectRequired("polygon", polygonChainId, dialEvm(config.PolygonWebsocketUrl))
	}()

	// Base and Arbitrum are optional: without a URL the chain is not registered
	// and its DEX feeds are skipped at chain-type lookup time.
	if config.BaseWebsocketUrl != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dial := dialEth(config.BaseWebsocketUrl, baseChainId)
			baseClient = connectChain("base", dial, dial)
		}()
	}
	if config.ArbitrumWebsocketUrl != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dial := dialEth(config.ArbitrumWebsocketUrl, arbitrumChainId)
			arbitrumClient = connectChain("arbitrum", dial, dial)
		}()
	}
	wg.Wait()

	chainIdToChainType := map[string]BlockchainType{
		ethId:     Ethereum,
		kaiaId:    Kaia,
		bscId:     BSC,
		polygonId: Polygon,
	}
	if baseClient != nil {
		chainIdToChainType[baseChainId] = Base
	}
	if arbitrumClient != nil {
		chainIdToChainType[arbitrumChainId] = Arbitrum
	}

	return &ChainReader{
		EthClient:          ethClient,
		KaiaClient:         kaiaClient,
		BscClient:          bscClient,
		PolygonClient:      polygonClient,
		BaseClient:         baseClient,
		ArbitrumClient:     arbitrumClient,
		RetryPeriod:        config.RetryInterval,
		ChainIdToChainType: chainIdToChainType,
		reads:              metrics.NewChainReads(),
	}, nil
}

// ActivateMetrics makes this reader the source of the per-chain last read
// metric. Call it when the reader takes over from a previous one.
func (c *ChainReader) ActivateMetrics() {
	c.reads.Activate()
}

// RetainMetrics drops the last read of every chain that is not one of
// chainIds, the chain IDs of the feeds still read with this reader.
func (c *ChainReader) RetainMetrics(chainIds []string) {
	chains := make(map[string]bool, len(chainIds))
	for _, id := range chainIds {
		if chain, ok := c.ChainIdToChainType[id]; ok {
			chains[chain.String()] = true
		}
	}
	c.reads.Retain(chains)
}

// Close closes all dialed clients. Unset optional chains (typed-nil) are skipped.
func (c *ChainReader) Close() {
	for _, cl := range []utils.ClientInterface{c.EthClient, c.KaiaClient, c.BscClient, c.PolygonClient, c.BaseClient, c.ArbitrumClient} {
		switch v := cl.(type) {
		case nil:
			continue
		case *eth_client.EthClient:
			if v == nil {
				continue
			}
		case *client.Client:
			if v == nil {
				continue
			}
		}
		cl.Close()
	}
}

func (c *ChainReader) BlockNumber(ctx context.Context, chainType BlockchainType) (*big.Int, error) {
	websocketClient := c.client(chainType)
	return websocketClient.BlockNumber(ctx)
}

func (c *ChainReader) Subscribe(ctx context.Context, opts ...SubscribeOption) error {
	config := &SubscribeConfig{
		ChainType: Ethereum,
	}

	for _, opt := range opts {
		opt(config)
	}

	if config.Address == "" {
		return errorSentinel.ErrChainWebsocketContractAddressNotfound
	}

	if config.Ch == nil {
		return errorSentinel.ErrChainWebsocketChannelNotfound
	}

	go c.handleSubscription(ctx, config)
	return nil
}

func (c *ChainReader) handleSubscription(ctx context.Context, config *SubscribeConfig) {
	initialTrigger := true
	for {
		blockNumber, err := c.getBlockNumber(ctx, config, initialTrigger)
		if err != nil {
			if ctx.Err() != nil {
				return // stop or refresh (#2985)
			}
			log.Error().Err(err).Msg("Failed to get block number, retrying")
			if !retryWithContext(ctx, c.RetryPeriod) {
				return
			}
			log.Debug().Err(err).Str("Player", "ChainReader").Msg("Retrying subscription")
			continue
		}

		query := kaia.FilterQuery{
			FromBlock: blockNumber,
			Addresses: []common.Address{common.HexToAddress(config.Address)},
			Topics:    config.Topics,
		}

		logs := make(chan types.Log)
		sub, err := c.client(config.ChainType).SubscribeFilterLogs(ctx, query, logs)
		if err != nil {
			if ctx.Err() != nil {
				return // stop or refresh (#2985)
			}
			log.Error().Err(err).Msg("Failed to subscribe, retrying")
			if !retryWithContext(ctx, c.RetryPeriod) {
				return
			}
			log.Debug().Err(err).Str("Player", "ChainReader").Msg("Retrying subscription")
			continue
		}
		// the configured start block applies to the first subscribe only; a
		// resubscribe starts from the head. Subscriptions don't replay history
		// either way, and DEX consumers re-read pool state by polling.
		initialTrigger = false

		processLogs(ctx, sub, logs, config.Ch)
		// release before resubscribing (a defer here would pile up per reconnect)
		sub.Unsubscribe()

		if !retryWithContext(ctx, c.RetryPeriod) {
			return
		}
		log.Debug().Str("Player", "ChainReader").Msg("Retrying subscription")
	}
}

func (c *ChainReader) getBlockNumber(ctx context.Context, config *SubscribeConfig, initialTrigger bool) (*big.Int, error) {
	if initialTrigger && config.BlockNumber != nil {
		return config.BlockNumber, nil
	}

	return c.client(config.ChainType).BlockNumber(ctx)
}

func (c *ChainReader) client(chainType BlockchainType) utils.ClientInterface {
	if chainType == Ethereum {
		return c.EthClient
	}

	if chainType == BSC {
		return c.BscClient
	}

	if chainType == Polygon {
		return c.PolygonClient
	}

	if chainType == Base {
		return c.BaseClient
	}

	if chainType == Arbitrum {
		return c.ArbitrumClient
	}

	return c.KaiaClient
}

func (c *ChainReader) ReadContractOnce(ctx context.Context, chain BlockchainType, contractAddressHex string, functionString string, args ...interface{}) (interface{}, error) {
	// a read cancelled by stop or refresh says nothing about the chain
	if !errors.Is(ctx.Err(), context.Canceled) {
		c.reads.Attempt(chain.String())
	}
	result, err := utils.ReadContract(ctx, c.client(chain), functionString, contractAddressHex, args...)
	// nor may it bring back a chain that RetainMetrics dropped
	if err == nil && !errors.Is(ctx.Err(), context.Canceled) {
		c.reads.Success(chain.String())
	}
	return result, err
}

func retryWithContext(ctx context.Context, duration time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(duration):
		return true
	}
}

// processLogs forwards logs to ch until the subscription fails or ctx is done.
func processLogs(ctx context.Context, sub kaia.Subscription, logs <-chan types.Log, ch chan<- types.Log) {
	for {
		select {
		case <-ctx.Done():
			return
		case err := <-sub.Err():
			if ctx.Err() != nil {
				return // stop or refresh (#2985)
			}
			log.Warn().Err(err).Msg("Error in subscription")
			return
		case vLog := <-logs:
			// a reorged-out log: consumers would treat the orphaned swap as a
			// fresh price
			if vLog.Removed {
				continue
			}
			select {
			case ch <- vLog:
			case <-ctx.Done():
				return
			}
		}
	}
}
