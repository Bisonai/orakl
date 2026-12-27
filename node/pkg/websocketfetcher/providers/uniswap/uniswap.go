package uniswap

import (
	"context"
	"math"
	"math/big"
	"time"

	"bisonai.com/orakl/node/pkg/chain/utils"
	"bisonai.com/orakl/node/pkg/chain/websocketchainreader"
	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"github.com/kaiachain/kaia/blockchain/types"
	"github.com/rs/zerolog/log"
)

type UniswapFetcher common.DexFetcher

const (
	SLOT0 = "function slot0() external view returns (uint160 sqrtPriceX96, int24 tick, uint16 observationIndex, uint16 observationCardinality, uint16 observationCardinalityNext, uint8 feeProtocol, bool unlocked)"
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

	return &UniswapFetcher{
		Feeds:                config.Feeds,
		FeedDataBuffer:       config.FeedDataBuffer,
		WebsocketChainReader: config.WebsocketChainReader,
		LatestEntries:        make(map[int32]*common.FeedData),
	}
}

func (f *UniswapFetcher) Run(ctx context.Context) {
	for _, feed := range f.Feeds {
		go f.run(ctx, feed)
		// sleep to avoid blockage from json rpc url rate limitation
		time.Sleep(1 * time.Second)
	}
}

func (f *UniswapFetcher) run(ctx context.Context, feed common.Feed) {
	// 1. get initial data once through contract call
	price, err := common.FetchInitialPrice(ctx, common.DefaultInitialPriceBackoff, "Uniswap", feed.ID, feed.Name, f.getInitialPriceFor(feed))
	if err != nil && ctx.Err() != nil {
		return // ctx cancelled (stop/refresh), not a fetch failure
	}
	if err != nil {
		log.Error().Str("Player", "Uniswap").Err(err).Msg("error in uniswap.run, failed to get initial price")
		return
	}

	now := time.Now()
	initialFeedData := &common.FeedData{
		FeedID:    feed.ID,
		Value:     *price,
		Timestamp: &now,
	}
	log.Debug().Str("Player", "Uniswap").Any("feedData", initialFeedData).Msg("initial price fetched")
	if !common.SendFeedData(ctx, f.FeedDataBuffer, initialFeedData) {
		return
	}

	f.Mutex.Lock()
	f.LatestEntries[feed.ID] = initialFeedData
	f.Mutex.Unlock()

	// 2. WSS Swap subscription — best effort, runs in the background.
	// Swap events give sub-poll-interval freshness when the pool is
	// active.  If the subscription drops or returns we keep polling.
	go func() {
		err := f.subscribeEvent(ctx, feed)
		switch {
		case err == nil:
		case ctx.Err() != nil:
			// stop or refresh, not a subscription failure (#2985)
			log.Debug().Str("Player", "Uniswap").Err(err).Msg("uniswap.run, subscribe event stopped")
		default:
			log.Error().Str("Player", "Uniswap").Err(err).Msg("error in uniswap.run, subscribe event ended")
		}
	}()

	// 3. heartbeat poll — see common.HeartbeatPoll for the loop body.
	// Runs in the foreground so its lifetime tracks ctx, not the WSS
	// subscription's success.
	common.HeartbeatPoll(ctx, common.GetDexPollInterval(), "Uniswap", feed.ID, feed.Name,
		f.getInitialPriceFor(feed),
		func(fd *common.FeedData) {
			if !common.SendFeedData(ctx, f.FeedDataBuffer, fd) {
				return
			}
			f.Mutex.Lock()
			f.LatestEntries[feed.ID] = fd
			f.Mutex.Unlock()
		},
	)
}

// getInitialPriceFor returns a function suitable for HeartbeatPoll that
// invokes f.getInitialPrice with the feed bound in.
func (f *UniswapFetcher) getInitialPriceFor(feed common.Feed) func(context.Context) (*float64, error) {
	return func(ctx context.Context) (*float64, error) {
		return f.getInitialPrice(ctx, feed)
	}
}

func (f *UniswapFetcher) getInitialPrice(ctx context.Context, feed common.Feed) (*float64, error) {
	definition, err := common.UnmarshalDexDefinition[common.DexFeedDefinition](feed.Definition)
	if err != nil {
		log.Error().Str("Player", "Uniswap").Err(err).Msg("error in uniswap.getInitialPrice, failed to unmarshal definition")
		return nil, err
	}
	return f.getPriceThroughSlotCall(ctx, definition)
}

func (f *UniswapFetcher) subscribeEvent(ctx context.Context, feed common.Feed) error {
	definition, err := common.UnmarshalDexDefinition[common.DexFeedDefinition](feed.Definition)
	if err != nil {
		log.Error().Str("Player", "Uniswap").Err(err).Msg("error in uniswap.getInitialPrice, failed to unmarshal definition")
		return err
	}

	return f.readSwapEvent(ctx, feed, definition)
}

func (f *UniswapFetcher) getPriceThroughSlotCall(ctx context.Context, definition *common.DexFeedDefinition) (*float64, error) {
	chainType, ok := f.WebsocketChainReader.ChainIdToChainType[definition.ChainId]
	if !ok {
		log.Error().Str("Player", "Uniswap").Str("chainId", definition.ChainId).Msg("error in uniswap.getInitialPrice, chain type not found")
		return nil, errorSentinel.ErrFetcherNoMatchingChainID
	}

	rawResult, err := f.WebsocketChainReader.ReadContractOnce(ctx, chainType, definition.Address, SLOT0)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err // stop or refresh (#2985)
		}
		log.Error().Str("Player", "Uniswap").Err(err).Msg("error in uniswap.getInitialPrice, failed to read contract")
		return nil, err
	}

	rawResultSlice, ok := rawResult.([]interface{})
	if !ok || len(rawResultSlice) < 1 {
		log.Error().Str("Player", "Uniswap").Msg("error in uniswap.getInitialPrice, failed to get slice result")
		return nil, errorSentinel.ErrFetcherFailedToGetDexResultSlice
	}

	sqrtPrice, ok := rawResultSlice[0].(*big.Int)
	if !ok {
		log.Error().Str("Player", "Uniswap").Msg("error in uniswap.getInitialPrice, failed to convert raw price")
		return nil, errorSentinel.ErrFetcherFailedBigIntConvert
	}

	return getTokenPrice(sqrtPrice, definition)
}

func (f *UniswapFetcher) readSwapEvent(ctx context.Context, feed common.Feed, definition *common.DexFeedDefinition) error {
	logChannel := make(chan types.Log)
	address := definition.Address

	chainType, ok := f.WebsocketChainReader.ChainIdToChainType[definition.ChainId]
	if !ok {
		log.Error().Str("Player", "Uniswap").Str("chainId", definition.ChainId).Msg("error in uniswap.getInitialPrice, chain type not found")
		return errorSentinel.ErrFetcherNoMatchingChainID
	}

	var eventName, input string
	var eventParseErr error

	eventName, input, _, eventParseErr = utils.ParseMethodSignature(EVENT)
	if eventParseErr != nil {
		log.Error().Str("Player", "Uniswap").Err(eventParseErr).Msg("error in uniswap.subscribeEvent, failed to parse method signature")
		return eventParseErr
	}

	swapEventABI, err := utils.GenerateEventABI(eventName, input)
	if err != nil {
		log.Error().Str("Player", "Uniswap").Err(err).Msg("error in uniswap.subscribeEvent, failed to generate event abi")
		return err
	}

	err = f.WebsocketChainReader.Subscribe(
		ctx,
		websocketchainreader.WithAddress(address),
		websocketchainreader.WithChannel(logChannel),
		websocketchainreader.WithChainType(chainType))
	if err != nil {
		log.Error().Str("Player", "Uniswap").Err(err).Msg("error in uniswap.subscribeEvent, failed to subscribe")
		return err
	}

	// Subscribe never closes logChannel, so ranging over it would leak this
	// goroutine after ctx is cancelled.
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case eventLog, ok := <-logChannel:
			if !ok {
				return nil
			}
			res, err := swapEventABI.Unpack(eventName, eventLog.Data)
			if err != nil {
				continue
			}
			sqrtPrice := res[2]
			price, err := getTokenPrice(sqrtPrice.(*big.Int), definition)
			if err != nil {
				log.Error().Str("Player", "Uniswap").Err(err).Msg("error in uniswap.subscribeEvent, failed to get token price")
				continue
			}
			now := time.Now()
			feedData := &common.FeedData{
				FeedID:    feed.ID,
				Value:     *price,
				Timestamp: &now,
			}
			log.Debug().Str("Player", "Uniswap").Any("feedData", feedData).Msg("price fetched")
			if !common.SendFeedData(ctx, f.FeedDataBuffer, feedData) {
				return ctx.Err()
			}
			f.Mutex.Lock()
			f.LatestEntries[feed.ID] = feedData
			f.Mutex.Unlock()
		}
	}
}

func getTokenPrice(sqrtPrice *big.Int, definition *common.DexFeedDefinition) (*float64, error) {
	decimal0 := definition.Token0Decimals
	decimal1 := definition.Token1Decimals
	if sqrtPrice == nil {
		return nil, errorSentinel.ErrFetcherInvalidInput
	}

	sqrtPriceX96Float := new(big.Float).SetInt(sqrtPrice)
	sqrtPriceX96Float.Quo(sqrtPriceX96Float, new(big.Float).SetFloat64(math.Pow(2, 96)))
	sqrtPriceX96Float.Mul(sqrtPriceX96Float, sqrtPriceX96Float)

	decimalDiff := new(big.Float).SetFloat64(math.Pow(10, float64(decimal1-decimal0)))

	datum := sqrtPriceX96Float.Quo(sqrtPriceX96Float, decimalDiff)
	if definition.Reciprocal != nil && *definition.Reciprocal {
		if datum == nil || datum.Sign() == 0 {
			return nil, errorSentinel.ErrFetcherDivisionByZero
		}
		datum = datum.Quo(new(big.Float).SetFloat64(1), datum)
	}

	result, _ := datum.Float64()

	return &result, nil
}
