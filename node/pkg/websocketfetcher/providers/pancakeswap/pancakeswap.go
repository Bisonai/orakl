package pancakeswap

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

type PancakeswapFetcher common.DexFetcher

const (
	SLOT0 = `function slot0() external view returns (
            uint160 sqrtPriceX96,
            int24 tick,
            uint16 observationIndex,
            uint16 observationCardinality,
            uint16 observationCardinalityNext,
            uint32 feeProtocol,
            bool unlocked
        )`
	EVENT = `event Swap(
        address indexed sender,
        address indexed recipient,
        int256 amount0,
        int256 amount1,
        uint160 sqrtPriceX96,
        uint128 liquidity,
        int24 tick,
        uint128 protocolFeesToken0,
        uint128 protocolFeesToken1
    )`
)

func New(opts ...common.DexFetcherOption) common.FetcherInterface {
	config := &common.DexFetcherConfig{}
	for _, opt := range opts {
		opt(config)
	}

	return &PancakeswapFetcher{
		Feeds:                config.Feeds,
		FeedDataBuffer:       config.FeedDataBuffer,
		WebsocketChainReader: config.WebsocketChainReader,
		LatestEntries:        make(map[int32]*common.FeedData),
	}
}

func (f *PancakeswapFetcher) Run(ctx context.Context) {
	for _, feed := range f.Feeds {
		go f.run(ctx, feed)
		// sleep to avoid blockage from json rpc url rate limitation
		time.Sleep(1 * time.Second)
	}
}

func (f *PancakeswapFetcher) run(ctx context.Context, feed common.Feed) {
	price, err := common.FetchInitialPrice(ctx, common.DefaultInitialPriceBackoff, "Pancakeswap", feed.ID, feed.Name, f.getInitialPriceFor(feed))
	if err != nil && ctx.Err() != nil {
		return // ctx cancelled (stop/refresh), not a fetch failure
	}
	if err != nil {
		log.Error().Str("Player", "Pancakeswap").Err(err).Msg("error in pancakeswap.run, failed to get initial price")
		return
	}

	now := time.Now()
	initialFeedData := &common.FeedData{
		FeedID:    feed.ID,
		Value:     *price,
		Timestamp: &now,
	}
	log.Debug().Str("Player", "Pancakeswap").Any("feedData", initialFeedData).Msg("initial price fetched")
	if !common.SendFeedData(ctx, f.FeedDataBuffer, initialFeedData) {
		return
	}

	f.Mutex.Lock()
	f.LatestEntries[feed.ID] = initialFeedData
	f.Mutex.Unlock()

	// WSS Swap subscription — background, best effort.
	go func() {
		err := f.subscribeEvent(ctx, feed)
		switch {
		case err == nil:
		case ctx.Err() != nil:
			// stop or refresh, not a subscription failure (#2985)
			log.Debug().Str("Player", "Pancakeswap").Err(err).Msg("pancakeswap.run, subscribe event stopped")
		default:
			log.Error().Str("Player", "Pancakeswap").Err(err).Msg("error in pancakeswap.run, subscribe event ended")
		}
	}()

	// Heartbeat poll — see uniswap.run() for the rationale.
	common.HeartbeatPoll(ctx, common.GetDexPollInterval(), "Pancakeswap", feed.ID, feed.Name,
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

func (f *PancakeswapFetcher) getInitialPriceFor(feed common.Feed) func(context.Context) (*float64, error) {
	return func(ctx context.Context) (*float64, error) {
		return f.getInitialPrice(ctx, feed)
	}
}

func (f *PancakeswapFetcher) getInitialPrice(ctx context.Context, feed common.Feed) (*float64, error) {
	definition, err := common.UnmarshalDexDefinition[common.DexFeedDefinition](feed.Definition)
	if err != nil {
		log.Error().Str("Player", "Pancakeswap").Err(err).Msg("error in pancakeswap.getInitialPrice, failed to unmarshal definition")
		return nil, err
	}

	return f.getPriceThroughSlotCall(ctx, definition)
}

func (f *PancakeswapFetcher) getPriceThroughSlotCall(ctx context.Context, definition *common.DexFeedDefinition) (*float64, error) {
	chainType, ok := f.WebsocketChainReader.ChainIdToChainType[definition.ChainId]
	if !ok {
		log.Error().Str("Player", "Pancakeswap").Str("chainId", definition.ChainId).Msg("error in pancakeswap.getPriceThroughSlotCall, chain type not found")
		return nil, errorSentinel.ErrFetcherNoMatchingChainID
	}

	rawResult, err := f.WebsocketChainReader.ReadContractOnce(ctx, chainType, definition.Address, SLOT0)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err // stop or refresh (#2985)
		}
		log.Error().Str("Player", "Pancakeswap").Err(err).Msg("error in pancakeswap.getPriceThroughSlotCall, failed to read contract")
		return nil, err
	}

	rawResultSlice, ok := rawResult.([]interface{})
	if !ok || len(rawResultSlice) < 1 {
		log.Error().Str("Player", "Pancakeswap").Msg("error in pancakeswap.getPriceThroughSlotCall, failed to get slice result")
		return nil, errorSentinel.ErrFetcherFailedToGetDexResultSlice
	}

	sqrtPrice, ok := rawResultSlice[0].(*big.Int)
	if !ok {
		log.Error().Str("Player", "Pancakeswap").Msg("error in pancakeswap.getPriceThroughSlotCall, failed to convert raw price")
		return nil, errorSentinel.ErrFetcherFailedBigIntConvert
	}

	return getTokenPrice(sqrtPrice, definition)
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

func (f *PancakeswapFetcher) subscribeEvent(ctx context.Context, feed common.Feed) error {
	definition, err := common.UnmarshalDexDefinition[common.DexFeedDefinition](feed.Definition)
	if err != nil {
		log.Error().Str("Player", "Pancakeswap").Err(err).Msg("error in pancakeswap.subscribeEvent, failed to unmarshal definition")
		return err
	}

	return f.readSwapEvent(ctx, feed, definition)
}

func (f *PancakeswapFetcher) readSwapEvent(ctx context.Context, feed common.Feed, definition *common.DexFeedDefinition) error {
	logChannel := make(chan types.Log)
	address := definition.Address

	chainType, ok := f.WebsocketChainReader.ChainIdToChainType[definition.ChainId]
	if !ok {
		log.Error().Str("Player", "Pancakeswap").Str("chainId", definition.ChainId).Msg("error in pancakeswap.readSwapEvent, chain type not found")
		return errorSentinel.ErrFetcherNoMatchingChainID
	}

	var eventName, input string
	var eventParseErr error

	eventName, input, _, eventParseErr = utils.ParseMethodSignature(EVENT)
	if eventParseErr != nil {
		log.Error().Str("Player", "Pancakeswap").Err(eventParseErr).Msg("error in pancakeswap.subscribeEvent, failed to parse method signature")
		return eventParseErr
	}

	swapEventABI, err := utils.GenerateEventABI(eventName, input)
	if err != nil {
		log.Error().Str("Player", "Pancakeswap").Err(err).Msg("error in pancakeswap.subscribeEvent, failed to generate event abi")
		return err
	}

	err = f.WebsocketChainReader.Subscribe(
		ctx,
		websocketchainreader.WithAddress(address),
		websocketchainreader.WithChannel(logChannel),
		websocketchainreader.WithChainType(chainType))
	if err != nil {
		log.Error().Str("Player", "Pancakeswap").Err(err).Msg("error in pancakeswap.subscribeEvent, failed to subscribe")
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
				log.Error().Str("Player", "Pancakeswap").Err(err).Msg("error in pancakeswap.subscribeEvent, failed to get token price")
				continue
			}
			now := time.Now()
			feedData := &common.FeedData{
				FeedID:    feed.ID,
				Value:     *price,
				Timestamp: &now,
			}
			log.Debug().Str("Player", "Pancakeswap").Any("feedData", feedData).Msg("price fetched")
			if !common.SendFeedData(ctx, f.FeedDataBuffer, feedData) {
				return ctx.Err()
			}
			f.Mutex.Lock()
			f.LatestEntries[feed.ID] = feedData
			f.Mutex.Unlock()
		}
	}
}
