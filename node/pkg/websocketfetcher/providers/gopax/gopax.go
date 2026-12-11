package gopax

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"bisonai.com/orakl/node/pkg/wss"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"nhooyr.io/websocket"
)

type GopaxFetcher common.Fetcher

func New(ctx context.Context, opts ...common.FetcherOption) (common.FetcherInterface, error) {
	config := &common.FetcherConfig{}
	for _, opt := range opts {
		opt(config)
	}

	fetcher := &GopaxFetcher{}
	fetcher.FeedMap = config.FeedMaps.Separated
	fetcher.FeedDataBuffer = config.FeedDataBuffer

	subscription := []any{
		Subscription{
			Name: "SubscribeToTickers",
		},
	}

	ws, err := wss.NewWebsocketHelper(ctx,
		wss.WithEndpoint(URL),
		wss.WithSubscriptions(subscription),
		wss.WithProxyPool(config.ProxyPool),
		wss.WithReadLimit(IncreasedReadLimit),
		wss.WithCustomReadFunc(fetcher.customReadFunc),
	)
	if err != nil {
		log.Error().Str("Player", "Gopax").Err(err).Msg("error in gopax.New")
		return nil, err
	}
	fetcher.Ws = ws
	return fetcher, nil
}

func (f *GopaxFetcher) handleMessage(ctx context.Context, message map[string]any) error {
	response, err := common.MessageToStruct[Response](message)
	if err != nil {
		return err
	}

	if response.Name == "SubscribeToTickers" {
		var initialResponse InitialResponse
		err := json.Unmarshal(response.Object, &initialResponse)
		if err != nil {
			return fmt.Errorf("failed to parse initial response: %v", response)
		}
		feedDataList := InitialResponseToFeedData(initialResponse, f.FeedMap)

		for _, feedData := range feedDataList {
			f.FeedDataBuffer <- feedData
		}
		return nil
	}

	if response.Name == "TickerEvent" {
		var tickers Tickers
		err := json.Unmarshal(response.Object, &tickers)
		if err != nil {
			return fmt.Errorf("failed to parse response: %v", response)
		}
		for _, ticker := range tickers {
			feedDataList, err := TickerToFeedData(ticker, f.FeedMap)
			if err != nil {
				if errors.Is(err, errorSentinel.ErrFetcherFeedNotFound) {
					continue
				}
				log.Error().Err(err).Str("Player", "Gopax").Msg("error in gopax.handleMessage, failed to convert ticker to feed data")
				continue
			}

			for _, feedData := range feedDataList {
				f.FeedDataBuffer <- feedData
			}
		}

		return nil
	}
	return nil
}

func (f *GopaxFetcher) Run(ctx context.Context) {
	f.Ws.Run(ctx, f.handleMessage)
}

func (f *GopaxFetcher) customReadFunc(ctx context.Context, conn *websocket.Conn) (map[string]interface{}, error) {
	var result map[string]interface{}
	_, data, err := conn.Read(ctx)
	if err != nil {
		log.WithLevel(wss.ReadErrorLevel(ctx, zerolog.ErrorLevel)).Str("Player", "Gopax").Err(err).Msg("error in gopax.customReadFunc, failed to read from websocket")
		return nil, err
	}

	rawResponse := string(data)

	if strings.HasPrefix(rawResponse, "\"primus::ping::") {
		log.Debug().Str("Player", "Gopax").Msg("received pong")
		// the read ctx carries the writer bound to the conn being read
		w, ok := wss.WriterFromContext(ctx)
		if !ok {
			log.Warn().Str("Player", "Gopax").Msg("no websocket writer in read ctx, ping not answered")
			return nil, nil
		}
		// async, so a slow write cannot hold up the read loop and its deadline;
		// WithoutCancel because the read ctx ends as soon as this returns
		pong := "\"primus::pong::" + rawResponse[15:]
		writeCtx := context.WithoutCancel(ctx)
		go func() {
			if err := w.RawWrite(writeCtx, pong); err != nil {
				log.Warn().Str("Player", "Gopax").Err(err).Msg("failed to answer primus ping")
			}
		}()

		return nil, nil
	}

	err = json.Unmarshal(data, &result)
	if err != nil {
		log.Error().Str("Player", "Gopax").Err(err).Msg("error in gopax.customReadFunc, failed to unmarshal data")
		return nil, err
	}

	return result, nil
}
