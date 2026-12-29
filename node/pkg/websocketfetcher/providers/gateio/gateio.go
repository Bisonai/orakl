package gateio

import (
	"context"
	"slices"
	"strings"
	"time"

	"bisonai.com/orakl/node/pkg/utils/arr"
	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"bisonai.com/orakl/node/pkg/wss"
	"github.com/rs/zerolog/log"
)

type GateioFetcher struct {
	common.Fetcher
	quotes *common.QuoteCache
}

func New(ctx context.Context, opts ...common.FetcherOption) (common.FetcherInterface, error) {
	config := &common.FetcherConfig{}
	for _, opt := range opts {
		opt(config)
	}

	fetcher := &GateioFetcher{quotes: common.NewQuoteCache()}
	fetcher.FeedMap = config.FeedMaps.Separated
	fetcher.FeedDataBuffer = config.FeedDataBuffer

	payload := []string{}
	for feed := range fetcher.FeedMap {
		payload = append(payload, strings.ReplaceAll(feed, "-", "_"))
	}

	maxBatchSize := 10
	splittedPayloads := arr.SplitByChunkSize(payload, maxBatchSize)
	channel := "spot.tickers"
	event := "subscribe"

	subscriptions := make([]any, 0, 2*len(splittedPayloads))
	for _, ch := range []string{channel, BookTickerChannel} {
		for _, sp := range splittedPayloads {
			subscriptions = append(subscriptions, Subscription{
				Time:    time.Now().Unix(),
				Channel: ch,
				Event:   event,
				Payload: sp,
			})
		}
	}

	ws, err := wss.NewWebsocketHelper(ctx,
		wss.WithEndpoint(URL),
		wss.WithSubscriptions(subscriptions),
		wss.WithProxyPool(config.ProxyPool))
	if err != nil {
		log.Error().Str("Player", "Gateio").Err(err).Msg("error in gateio.New")
		return nil, err
	}
	fetcher.Ws = ws
	return fetcher, nil
}

func (f *GateioFetcher) handleMessage(ctx context.Context, message map[string]any) error {
	if message["event"] == "subscribe" && message["error"] != nil {
		return f.handleSubscribeRejection(ctx, message)
	}
	if message["channel"] == BookTickerChannel {
		return f.handleBookTicker(message)
	}
	response, err := common.MessageToStruct[Response](message)
	if err != nil {
		log.Error().Str("Player", "Gateio").Err(err).Msg("error in MessageToResponse")
		return err
	}

	if response.Channel != "spot.tickers" || response.Result.Last == "" {
		return nil
	}

	feedDataList, err := ResponseToFeedData(response, f.FeedMap)
	if err != nil {
		log.Error().Str("Player", "Gateio").Err(err).Msg("error in ResponseToFeedData")
		return err
	}

	for _, feedData := range feedDataList {
		f.FeedDataBuffer <- f.quotes.ApplyTrade(feedData)
	}

	return nil
}

// handleSubscribeRejection logs a rejected subscribe and, if one unknown pair
// caused it, subscribes the other pairs of the request again. Every resend has
// fewer pairs than the rejected request, so repeated rejections come to an end.
func (f *GateioFetcher) handleSubscribeRejection(ctx context.Context, message map[string]any) error {
	rejection, err := common.MessageToStruct[SubscribeRejection](message)
	if err != nil {
		log.Error().Str("Player", "Gateio").Err(err).Msg("error in gateio.handleSubscribeRejection")
		return err
	}
	log.Warn().Str("Player", "Gateio").
		Str("channel", rejection.Channel).
		Str("error", rejection.Error.Message).
		Strs("pairs", rejection.Payload).
		Msg("gateio rejected a subscription")

	unknown, ok := strings.CutPrefix(rejection.Error.Message, unknownPairPrefix)
	if !ok {
		return nil
	}
	rest := slices.DeleteFunc(slices.Clone(rejection.Payload), func(pair string) bool { return pair == unknown })
	if len(rest) == 0 || len(rest) == len(rejection.Payload) {
		return nil
	}

	// resend on the connection the rejection came on
	w, ok := wss.WriterFromContext(ctx)
	if !ok {
		return wss.ErrNoConnWriter
	}
	return w.Write(ctx, Subscription{
		Time:    time.Now().Unix(),
		Channel: rejection.Channel,
		Event:   "subscribe",
		Payload: rest,
	})
}

func (f *GateioFetcher) handleBookTicker(message map[string]any) error {
	book, err := common.MessageToStruct[BookTickerResponse](message)
	if err != nil {
		log.Error().Str("Player", "Gateio").Err(err).Msg("error in gateio.handleBookTicker")
		return err
	}
	if book.Event != "update" {
		return nil
	}
	ids, exists := f.FeedMap[strings.Replace(book.Result.CurrencyPair, "_", "-", 1)]
	if !exists {
		return nil
	}
	bid, err := common.PriceStringToFloat64(book.Result.Bid)
	if err != nil {
		return nil
	}
	ask, err := common.PriceStringToFloat64(book.Result.Ask)
	if err != nil {
		return nil
	}
	for _, feedData := range f.quotes.ApplyBook(ids, bid, ask, time.UnixMilli(book.Result.Timestamp)) {
		f.FeedDataBuffer <- feedData
	}
	return nil
}

func (f *GateioFetcher) Run(ctx context.Context) {
	f.Ws.Run(ctx, f.handleMessage)
}
