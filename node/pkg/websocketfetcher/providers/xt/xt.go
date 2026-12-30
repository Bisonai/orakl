package xt

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"bisonai.com/orakl/node/pkg/wss"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"nhooyr.io/websocket"
)

type XtFetcher struct {
	common.Fetcher
	quotes *common.QuoteCache
}

const pingInterval = 10 * time.Second

func New(ctx context.Context, opts ...common.FetcherOption) (common.FetcherInterface, error) {
	config := &common.FetcherConfig{}
	for _, opt := range opts {
		opt(config)
	}

	fetcher := &XtFetcher{quotes: common.NewQuoteCache()}
	fetcher.FeedMap = config.FeedMaps.Separated
	fetcher.FeedDataBuffer = config.FeedDataBuffer

	subscriptions := []any{}
	for feed := range fetcher.FeedMap {
		symbol := strings.ReplaceAll(feed, "-", "_")
		symbol = strings.ToLower(symbol)
		// The ticker is pushed on trades only; depth (top 5) also on book
		// changes.
		params := []string{
			fmt.Sprintf("ticker@%s", symbol),
			fmt.Sprintf("depth@%s,5", symbol)}

		subscriptions = append(subscriptions, Subscription{
			Method: "subscribe",
			Params: params,
			ID:     uuid.New().String(),
		})
	}

	ws, err := wss.NewWebsocketHelper(ctx,
		wss.WithCustomReadFunc(fetcher.customReadFunc),
		wss.WithCompressionMode(),
		wss.WithEndpoint(URL),
		wss.WithSubscriptions(subscriptions),
		wss.WithKeepalive(pingInterval, ping),
		wss.WithProxyPool(config.ProxyPool))
	if err != nil {
		log.Error().Str("Player", "Xt").Err(err).Msg("error in xt.New")
		return nil, err
	}

	fetcher.Ws = ws
	return fetcher, nil
}

func (f *XtFetcher) handleMessage(ctx context.Context, message map[string]any) error {
	if message == nil {
		return nil
	}
	raw, err := common.MessageToStruct[Response](message)
	if err != nil {
		log.Error().Str("Player", "Xt").Err(err).Msg("error in xt.handleMessage, failed to parse response")
		return err
	}
	if raw.Topic == "depth" {
		return f.handleDepth(message)
	}
	if raw.Topic != "ticker" {
		if code, ok := message["code"].(float64); ok && code != 0 {
			log.Warn().Str("Player", "Xt").
				Any("code", message["code"]).
				Any("message", message["msg"]).
				Msg("xt returned an error response")
		}
		return nil
	}

	feedDataList, err := ResponseToFeedData(raw, f.FeedMap)
	if err != nil {
		log.Warn().Str("Player", "Xt").Err(err).Msg("error in xt.handleMessage, failed to convert response to feed data")
		return err
	}

	for _, feedData := range feedDataList {
		f.FeedDataBuffer <- f.quotes.ApplyTrade(feedData)
	}

	return nil
}

func (f *XtFetcher) handleDepth(message map[string]any) error {
	depth, err := common.MessageToStruct[DepthResponse](message)
	if err != nil {
		log.Error().Str("Player", "Xt").Err(err).Msg("error in xt.handleDepth")
		return err
	}
	ids, exists := f.FeedMap[strings.ToUpper(strings.ReplaceAll(depth.Data.Symbol, "_", "-"))]
	if !exists {
		return nil
	}
	bid, err := common.TopPrice(depth.Data.Bids)
	if err != nil {
		return nil
	}
	ask, err := common.TopPrice(depth.Data.Asks)
	if err != nil {
		return nil
	}
	for _, feedData := range f.quotes.ApplyBook(ids, bid, ask, time.Now()) {
		f.FeedDataBuffer <- feedData
	}
	return nil
}

func (f *XtFetcher) Run(ctx context.Context) {
	f.Ws.Run(ctx, f.handleMessage)
}

// ping is the client keepalive, sent every pingInterval on each connection.
func ping(ctx context.Context, w wss.ConnWriter) error {
	return w.RawWrite(ctx, "ping")
}

func (f *XtFetcher) customReadFunc(ctx context.Context, conn *websocket.Conn) (map[string]interface{}, error) {
	var result map[string]interface{}
	_, data, err := conn.Read(ctx)
	if err != nil {
		log.WithLevel(wss.ReadErrorLevel(ctx, zerolog.ErrorLevel)).Str("Player", "Xt").Err(err).Msg("error in xt.customReadFunc, failed to read from websocket")
		return nil, err
	}
	if string(data) == "pong" {
		log.Debug().Str("Player", "Xt").Msg("received pong")
		return nil, nil
	}

	err = json.Unmarshal(data, &result)
	if err != nil {
		log.Error().Str("Player", "Xt").Err(err).Msg("error in xt.customReadFunc, failed to unmarshal data")
		return nil, err
	}

	return result, nil
}
