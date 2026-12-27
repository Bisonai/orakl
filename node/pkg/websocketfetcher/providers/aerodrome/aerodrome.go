// Package aerodrome reads Aerodrome Slipstream (concentrated liquidity) pools
// on Base, definition type "AerodromePool". Velodrome Slipstream pools share
// the same interface.
//
// Slipstream is a Uniswap V3 fork whose slot0() has no feeProtocol, i.e. 6
// return values instead of 7, so the uniswap provider cannot decode it. Its
// Swap event is identical to Uniswap V3's.
package aerodrome

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/kaiachain/kaia/accounts/abi"
	"github.com/kaiachain/kaia/blockchain/types"
	kaiacommon "github.com/kaiachain/kaia/common"
	"github.com/rs/zerolog/log"

	"bisonai.com/orakl/node/pkg/chain/utils"
	"bisonai.com/orakl/node/pkg/chain/websocketchainreader"
	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
)

type AerodromeFetcher common.DexFetcher

const (
	player = "Aerodrome"

	SLOT0 = "function slot0() external view returns (uint160 sqrtPriceX96, int24 tick, uint16 observationIndex, uint16 observationCardinality, uint16 observationCardinalityNext, bool unlocked)"
	EVENT = `event Swap(
    address indexed sender,
    address indexed recipient,
    int256 amount0,
    int256 amount1,
    uint160 sqrtPriceX96,
    uint128 liquidity,
    int24 tick
  )`
)

func New(opts ...common.DexFetcherOption) common.FetcherInterface {
	config := &common.DexFetcherConfig{}
	for _, opt := range opts {
		opt(config)
	}

	return &AerodromeFetcher{
		Feeds:                config.Feeds,
		FeedDataBuffer:       config.FeedDataBuffer,
		WebsocketChainReader: config.WebsocketChainReader,
		LatestEntries:        make(map[int32]*common.FeedData),
	}
}

func (f *AerodromeFetcher) Run(ctx context.Context) {
	for _, feed := range f.Feeds {
		go f.run(ctx, feed)
		// sleep to avoid blockage from json rpc url rate limitation
		time.Sleep(1 * time.Second)
	}
}

func (f *AerodromeFetcher) run(ctx context.Context, feed common.Feed) {
	definition, err := common.UnmarshalDexDefinition[common.DexFeedDefinition](feed.Definition)
	if err != nil {
		log.Error().Str("Player", player).Str("feed", feed.Name).Err(err).Msg("error in aerodrome.run, failed to unmarshal definition")
		return
	}
	getPrice := func(ctx context.Context) (*float64, error) {
		return f.getPriceThroughSlotCall(ctx, definition)
	}

	price, err := common.FetchInitialPrice(ctx, common.DefaultInitialPriceBackoff, player, feed.ID, feed.Name, getPrice)
	if err != nil && ctx.Err() != nil {
		return // ctx cancelled (stop/refresh), not a fetch failure
	}
	if err != nil {
		log.Error().Str("Player", player).Str("feed", feed.Name).Err(err).Msg("error in aerodrome.run, failed to get initial price")
		return
	}
	now := time.Now()
	if !f.emit(ctx, &common.FeedData{FeedID: feed.ID, Value: *price, Timestamp: &now}) {
		return
	}

	// Swap subscription — background, best effort; see uniswap.run().
	go func() {
		err := f.subscribeSwaps(ctx, feed, definition)
		if err != nil && ctx.Err() == nil {
			log.Error().Str("Player", player).Str("feed", feed.Name).Err(err).Msg("error in aerodrome.run, subscribe event ended")
		}
	}()

	common.HeartbeatPoll(ctx, common.GetDexPollInterval(), player, feed.ID, feed.Name, getPrice,
		func(feedData *common.FeedData) { f.emit(ctx, feedData) })
}

// emit reports whether feedData was sent, see common.SendFeedData.
func (f *AerodromeFetcher) emit(ctx context.Context, feedData *common.FeedData) bool {
	if !common.SendFeedData(ctx, f.FeedDataBuffer, feedData) {
		return false
	}
	f.Lock()
	f.LatestEntries[feedData.FeedID] = feedData
	f.Unlock()
	return true
}

func (f *AerodromeFetcher) chainType(definition *common.DexFeedDefinition) (websocketchainreader.BlockchainType, error) {
	chainType, ok := f.WebsocketChainReader.ChainIdToChainType[definition.ChainId]
	if !ok {
		// e.g. BASE_WEBSOCKET_URL not set on this node
		return 0, fmt.Errorf("%w: %s", errorSentinel.ErrFetcherNoMatchingChainID, definition.ChainId)
	}
	return chainType, nil
}

func (f *AerodromeFetcher) getPriceThroughSlotCall(ctx context.Context, definition *common.DexFeedDefinition) (*float64, error) {
	chainType, err := f.chainType(definition)
	if err != nil {
		return nil, err
	}

	rawResult, err := f.WebsocketChainReader.ReadContractOnce(ctx, chainType, definition.Address, SLOT0)
	if err != nil {
		return nil, err
	}

	rawResultSlice, ok := rawResult.([]interface{})
	if !ok || len(rawResultSlice) < 1 {
		return nil, errorSentinel.ErrFetcherFailedToGetDexResultSlice
	}

	sqrtPrice, ok := rawResultSlice[0].(*big.Int)
	if !ok {
		return nil, errorSentinel.ErrFetcherFailedBigIntConvert
	}

	return getTokenPrice(sqrtPrice, definition)
}

func swapEventABI() (*abi.ABI, string, error) {
	eventName, input, _, err := utils.ParseMethodSignature(EVENT)
	if err != nil {
		return nil, "", err
	}
	eventABI, err := utils.GenerateEventABI(eventName, input)
	if err != nil {
		return nil, "", err
	}
	return eventABI, eventName, nil
}

func (f *AerodromeFetcher) subscribeSwaps(ctx context.Context, feed common.Feed, definition *common.DexFeedDefinition) error {
	chainType, err := f.chainType(definition)
	if err != nil {
		return err
	}
	eventABI, eventName, err := swapEventABI()
	if err != nil {
		return err
	}

	logChannel := make(chan types.Log)
	err = f.WebsocketChainReader.Subscribe(
		ctx,
		websocketchainreader.WithAddress(definition.Address),
		websocketchainreader.WithChannel(logChannel),
		websocketchainreader.WithChainType(chainType),
		websocketchainreader.WithTopics([][]kaiacommon.Hash{{eventABI.Events[eventName].ID}}))
	if err != nil {
		return err
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case eventLog, ok := <-logChannel:
			if !ok {
				return nil
			}
			price, err := priceFromSwap(eventABI, eventName, eventLog.Data, definition)
			if err != nil {
				log.Error().Str("Player", player).Str("feed", feed.Name).Err(err).Msg("error in aerodrome.subscribeSwaps, failed to read swap event")
				continue
			}
			now := time.Now()
			if !f.emit(ctx, &common.FeedData{FeedID: feed.ID, Value: *price, Timestamp: &now}) {
				return nil
			}
		}
	}
}

func priceFromSwap(eventABI *abi.ABI, eventName string, data []byte, definition *common.DexFeedDefinition) (*float64, error) {
	// non-indexed fields: amount0, amount1, sqrtPriceX96, liquidity, tick
	res, err := eventABI.Unpack(eventName, data)
	if err != nil {
		return nil, err
	}
	if len(res) < 3 {
		return nil, errorSentinel.ErrFetcherFailedToGetDexResultSlice
	}
	sqrtPrice, ok := res[2].(*big.Int)
	if !ok {
		return nil, errorSentinel.ErrFetcherFailedBigIntConvert
	}
	return getTokenPrice(sqrtPrice, definition)
}

// getTokenPrice returns token1 per token0, or its inverse with "reciprocal".
func getTokenPrice(sqrtPrice *big.Int, definition *common.DexFeedDefinition) (*float64, error) {
	// 0 = pool not initialized; never publish it as a price
	if sqrtPrice == nil || sqrtPrice.Sign() <= 0 {
		return nil, errorSentinel.ErrFetcherInvalidInput
	}

	price := new(big.Float).SetInt(sqrtPrice)
	price.Quo(price, new(big.Float).SetFloat64(math.Pow(2, 96)))
	price.Mul(price, price)
	price.Quo(price, new(big.Float).SetFloat64(math.Pow(10, float64(definition.Token1Decimals-definition.Token0Decimals))))
	if definition.Reciprocal != nil && *definition.Reciprocal {
		price.Quo(new(big.Float).SetFloat64(1), price)
	}

	result, _ := price.Float64()
	return &result, nil
}
