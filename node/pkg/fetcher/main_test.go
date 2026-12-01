//nolint:all
package fetcher

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"bisonai.com/orakl/node/pkg/bus"
	"bisonai.com/orakl/node/pkg/db"
	"bisonai.com/orakl/node/pkg/nodeconfig"
	"bisonai.com/orakl/node/pkg/testutil/testenv"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

const (
	mockReply0 = `{
    "mins": 5,
    "price": "1.01827085",
    "closeTime": 1597204784937
  }`

	mockReply1 = `{
    "retCode": 0,
    "retMsg": "OK",
    "result": {
      "category": "",
      "list": [
        {
          "symbol": "DOGEUSDT",
          "bidPrice": "0.15845",
          "askPrice": "0.15846",
          "lastPrice": "0.15845",
          "lastTickDirection": "ZeroMinusTick",
          "prevPrice24h": "0.16706",
          "price24hPcnt": "-0.051538",
          "highPrice24h": "0.17140",
          "lowPrice24h": "0.15147",
          "prevPrice1h": "0.15671",
          "markPrice": "0.15846",
          "indexPrice": "0.15839",
          "openInterest": "1522687772",
          "turnover24h": "773341302.2606",
          "volume24h": "4789388852.0000",
          "fundingRate": "0.0001",
          "nextFundingTime": "1716537600000",
          "predictedDeliveryPrice": "",
          "basisRate": "",
          "deliveryFeeRate": "",
          "deliveryTime": "0",
          "openInterestValue": "241285104.35"
        }
      ]
    },
    "retExtInfo": {

    },
    "time": 1716537538486
  }`
)

type TestItems struct {
	messageBus      *bus.MessageBus
	app             *App
	insertedConfigs []nodeconfig.Config
	insertedFeeds   []nodeconfig.Feed
	mockDataSource  []*httptest.Server
	aggChan         <-chan bus.Message
}

// setup skips t unless the DEX chain websocket URLs are set: every caller
// runs app.initialize, which dials them through the websocket fetcher.
func setup(t *testing.T, ctx context.Context) (func() error, *TestItems, error) {
	t.Helper()
	testenv.Env(t, "KAIA_WEBSOCKET_URL", "ETH_WEBSOCKET_URL", "BSC_WEBSOCKET_URL", "POLYGON_WEBSOCKET_URL")

	var testItems = new(TestItems)
	mb := bus.New(100)

	app := New(mb)
	app.Configs = nodeconfig.New()

	mockDataSource1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(mockReply0))
	}))

	mockDataSource2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(mockReply1))
	}))

	testItems.mockDataSource = []*httptest.Server{mockDataSource1, mockDataSource2}
	testItems.messageBus = mb
	testItems.app = app
	testItems.aggChan = mb.Subscribe(bus.AGGREGATOR)

	configs, feeds, err := insertSampleData(ctx, testItems)
	if err != nil {
		return nil, nil, err
	}
	testItems.insertedConfigs = configs
	testItems.insertedFeeds = feeds

	return cleanup(ctx, testItems), testItems, nil
}

func insertSampleData(ctx context.Context, testItems *TestItems) ([]nodeconfig.Config, []nodeconfig.Feed, error) {
	var sampleData = []string{`{
    "name": "DAI-USDT",
    "feeds": [
      {
        "name": "Binance-DAI-USDT",
        "definition": {
          "url": "` + testItems.mockDataSource[0].URL + `",
          "headers": {
            "Content-Type": "application/json"
          },
          "method": "GET",
          "reducers": [
            {
              "function": "PARSE",
              "args": [
                "price"
              ]
            },
            {
              "function": "POW10",
              "args": 8
            },
            {
              "function": "ROUND"
            }
          ]
        }
      },
      {
        "name": "UniswapV3-DAI-USDT",
        "definition": {
          "chainId": "1",
          "address": "0x48da0965ab2d2cbf1c17c09cfb5cbe67ad5b1406",
          "type": "UniswapPool",
          "token0Decimals": 18,
          "token1Decimals": 6
        }
      }
    ],
    "fetchInterval": 2000,
    "aggregateInterval": 5000,
    "submitInterval": 15000
  }`, `{
  "name": "DOGE-USDT",
  "feeds": [
    {
      "name": "Bybit-DOGE-USDT",
      "definition": {
        "url": "` + testItems.mockDataSource[1].URL + `",
        "headers": {
          "Content-Type": "application/json"
        },
        "method": "GET",
        "reducers": [
          {
            "function": "PARSE",
            "args": [
              "result",
              "list"
            ]
          },
          {
            "function": "INDEX",
            "args": 0
          },
          {
            "function": "PARSE",
            "args": [
              "lastPrice"
            ]
          },
          {
            "function": "POW10",
            "args": 8
          },
          {
            "function": "ROUND"
          }
        ]
      }
    }
  ],
  "fetchInterval": 2000,
  "aggregateInterval": 5000,
  "submitInterval": 15000
  }`}

	var insertData = make([]nodeconfig.Entry, len(sampleData))
	for i := range insertData {
		err := json.Unmarshal([]byte(sampleData[i]), &insertData[i])
		if err != nil {
			return nil, nil, err
		}
	}

	store := testItems.app.Configs
	if err := store.Set(insertData); err != nil {
		return nil, nil, err
	}
	configs := store.Configs()
	var feeds []nodeconfig.Feed
	for _, config := range configs {
		feeds = append(feeds, store.Feeds(config.ID)...)
	}
	return configs, feeds, nil
}

func cleanup(ctx context.Context, testItems *TestItems) func() error {
	return func() error {
		err := testItems.app.stopAllFetchers(ctx)
		if err != nil {
			return err
		}

		for _, server := range testItems.mockDataSource {
			server.Close()
		}

		return nil
	}
}

func TestMain(m *testing.M) {
	zerolog.SetGlobalLevel(zerolog.ErrorLevel)
	// set once, before any test goroutine logs; captureLogs swaps testLogs' target
	log.Logger = zerolog.New(testLogs).With().Timestamp().Logger()
	// setup
	code := m.Run()

	db.CloseRedis()

	// teardown
	os.Exit(code)
}
