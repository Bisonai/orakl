package gateio

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/utils/arr"
	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"bisonai.com/orakl/node/pkg/wss"
	"github.com/rs/zerolog/log"
)

type GateioFetcher struct {
	common.Fetcher
	quotes *common.QuoteCache

	mu      sync.Mutex
	batches []*subscriptionBatch
}

type subscriptionBatch struct {
	channel string
	pairs   []string
}

var unknownPairPattern = regexp.MustCompile(`unknown currency pair: ([A-Za-z0-9_]+)`)

// unknownPair returns the pair named by an "unknown currency pair" subscribe
// error, or "" if the message carries none.
func unknownPair(message map[string]any) string {
	if message["event"] != "subscribe" && message["error"] == nil {
		return ""
	}
	raw, err := json.Marshal(map[string]any{"error": message["error"], "result": message["result"]})
	if err != nil {
		return ""
	}
	match := unknownPairPattern.FindSubmatch(raw)
	if match == nil {
		return ""
	}
	return string(match[1])
}

// handleUnknownPair removes pair from the batches it belongs to and
// resubscribes each changed batch without it. Nothing is sent when the pair
// is not in a batch or the batch becomes empty, so it cannot loop.
func (f *GateioFetcher) handleUnknownPair(ctx context.Context, channel string, pair string) {
	log.Warn().Str("Player", "Gateio").Str("provider", "gateio").Str("pair", pair).Msg("unknown currency pair on subscribe")

	resend := []Subscription{}
	f.mu.Lock()
	for _, b := range f.batches {
		if channel != "" && b.channel != channel {
			continue
		}
		remaining := make([]string, 0, len(b.pairs))
		for _, p := range b.pairs {
			if p != pair {
				remaining = append(remaining, p)
			}
		}
		if len(remaining) == len(b.pairs) {
			continue
		}
		b.pairs = remaining
		if len(remaining) == 0 {
			continue
		}
		resend = append(resend, Subscription{
			Time:    time.Now().Unix(),
			Channel: b.channel,
			Event:   "subscribe",
			Payload: append([]string(nil), remaining...),
		})
	}
	f.mu.Unlock()

	if len(resend) == 0 {
		return
	}
	writer, ok := wss.WriterFromContext(ctx)
	if !ok {
		log.Warn().Str("Player", "Gateio").Msg("no websocket writer to resubscribe")
		return
	}
	for _, sub := range resend {
		if err := writer.Write(ctx, sub); err != nil {
			log.Error().Str("Player", "Gateio").Err(err).Msg("error resubscribing without unknown pair")
		}
	}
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
			fetcher.batches = append(fetcher.batches, &subscriptionBatch{
				channel: ch,
				pairs:   append([]string(nil), sp...),
			})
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
	if pair := unknownPair(message); pair != "" {
		channel, _ := message["channel"].(string)
		f.handleUnknownPair(ctx, channel, pair)
		return nil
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
