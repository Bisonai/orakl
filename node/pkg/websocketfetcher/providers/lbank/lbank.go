package lbank

import (
	"context"
	"strings"
	"time"

	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"bisonai.com/orakl/node/pkg/wss"
	"github.com/rs/zerolog/log"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

type LbankFetcher struct {
	common.Fetcher
	quotes *common.QuoteCache
}

// connParams are the endpoint and timings of the connection; tests shorten
// them.
type connParams struct {
	endpoint       string
	subscribeDelay time.Duration
	readTimeout    time.Duration
}

func New(ctx context.Context, opts ...common.FetcherOption) (common.FetcherInterface, error) {
	fetcher, err := newFetcher(ctx, connParams{endpoint: URL, subscribeDelay: SubscribeDelay, readTimeout: ReadTimeout}, opts...)
	if err != nil {
		// no typed nil in the interface
		return nil, err
	}
	return fetcher, nil
}

func newFetcher(ctx context.Context, params connParams, opts ...common.FetcherOption) (*LbankFetcher, error) {
	config := &common.FetcherConfig{}
	for _, opt := range opts {
		opt(config)
	}

	fetcher := &LbankFetcher{quotes: common.NewQuoteCache()}
	fetcher.FeedMap = config.FeedMaps.Separated
	fetcher.FeedDataBuffer = config.FeedDataBuffer

	subscriptions := []any{}
	for feed := range fetcher.FeedMap {
		symbol := strings.ToLower(strings.ReplaceAll(feed, "-", "_"))

		subscriptions = append(subscriptions,
			Subscription{Action: "subscribe", Subscribe: "tick", Pair: symbol},
			Subscription{Action: "subscribe", Subscribe: "depth", Pair: symbol, Depth: "5"})
	}

	ws, err := wss.NewWebsocketHelper(ctx,
		wss.WithEndpoint(params.endpoint),
		wss.WithSubscriptions(subscriptions),
		// 2 subscriptions per symbol; with the default 1s pause the first
		// read would start minutes after each (re)connect
		wss.WithSubscribeDelay(params.subscribeDelay),
		wss.WithInactivityTimeout(params.readTimeout),
		wss.WithCustomReadFunc(fetcher.readData),
		wss.WithProxyPool(config.ProxyPool))
	if err != nil {
		log.Error().Str("Player", "Lbank").Err(err).Msg("error in lbank.New")
		return nil, err
	}

	fetcher.Ws = ws
	return fetcher, nil
}

// readData is the helper's read func. Only tick and depth pushes are returned,
// so only they reset ReadTimeout; anything else is handled here. lbank pings
// every 60s, which would otherwise keep a connection without data open.
func (f *LbankFetcher) readData(ctx context.Context, conn *websocket.Conn) (map[string]any, error) {
	var message map[string]any
	if err := wsjson.Read(ctx, conn, &message); err != nil {
		return nil, err
	}
	if message["type"] == "tick" || message["type"] == "depth" {
		return message, nil
	}
	// the pong must not depend on how much of the read deadline is left
	if err := f.handleMessage(context.WithoutCancel(ctx), message); err != nil {
		log.Warn().Str("Player", "Lbank").Err(err).Msg("error handling lbank message")
	}
	return nil, nil
}

func (f *LbankFetcher) handleMessage(ctx context.Context, message map[string]any) error {
	if _, exists := message["ping"]; exists {
		ping, err := common.MessageToStruct[Ping](message)
		if err != nil {
			log.Error().Str("Player", "Lbank").Err(err).Msg("error in MessageToPing")
			return err
		}
		// reply on the connection the ping came on
		w, ok := wss.WriterFromContext(ctx)
		if !ok {
			return wss.ErrNoConnWriter
		}
		return w.Write(ctx, Pong{
			Action: "pong",
			Pong:   ping.Ping,
		})
	}
	response, err := common.MessageToStruct[Response](message)
	if err != nil {
		log.Error().Str("Player", "Lbank").Err(err).Msg("error in MessageToResponse")
		return err
	}
	if response.Type == "depth" {
		return f.handleDepth(message)
	}
	if response.Type != "tick" {
		if message["status"] == "error" {
			log.Warn().Str("Player", "Lbank").
				Any("message", message["message"]).
				Msg("lbank returned an error response")
		}
		return nil
	}
	feedDataList, err := ResponseToFeedData(response, f.FeedMap)
	if err != nil {
		log.Error().Str("Player", "Lbank").Err(err).Msg("error in ResponseToFeedData")
		return err
	}

	for _, feedData := range feedDataList {
		f.FeedDataBuffer <- f.quotes.ApplyTrade(feedData)
	}

	return nil
}

func (f *LbankFetcher) handleDepth(message map[string]any) error {
	depth, err := common.MessageToStruct[DepthResponse](message)
	if err != nil {
		log.Error().Str("Player", "Lbank").Err(err).Msg("error in lbank.handleDepth")
		return err
	}
	ids, exists := f.FeedMap[strings.ToUpper(strings.ReplaceAll(depth.Pair, "_", "-"))]
	if !exists {
		return nil
	}
	bid, err := common.TopPrice(depth.Depth.Bids)
	if err != nil {
		return nil
	}
	ask, err := common.TopPrice(depth.Depth.Asks)
	if err != nil {
		return nil
	}
	ts, err := ParseTS(depth.TS)
	if err != nil {
		ts = time.Now()
	}
	for _, feedData := range f.quotes.ApplyBook(ids, bid, ask, ts) {
		f.FeedDataBuffer <- feedData
	}
	return nil
}

func (f *LbankFetcher) Run(ctx context.Context) {
	f.Ws.Run(ctx, f.handleMessage)
}
