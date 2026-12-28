package websocketfetcher

import (
	"bytes"
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"bisonai.com/orakl/node/pkg/chain/utils"
	"bisonai.com/orakl/node/pkg/chain/websocketchainreader"
	"bisonai.com/orakl/node/pkg/metrics"
	metricnames "bisonai.com/orakl/node/pkg/metrics/names"
	"bisonai.com/orakl/node/pkg/websocketfetcher/common"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubFetcher struct{ _ int }

func (s *stubFetcher) Run(context.Context) {}

type stubClient struct {
	utils.ClientInterface
	closed bool
}

func (s *stubClient) Close() { s.closed = true }

// Init is re-run on refresh; fetchers from a previous Init must not survive.
func TestInitResetsFetchersOnReinit(t *testing.T) {
	// Force initializeDex to fail fast (no dial, no DB) after initializeCex.
	for _, k := range []string{"KAIA_WEBSOCKET_URL", "ETH_WEBSOCKET_URL", "BSC_WEBSOCKET_URL", "POLYGON_WEBSOCKET_URL"} {
		t.Setenv(k, "")
	}

	feeds := []common.Feed{
		{ID: 1, Name: "binance-wss-BTC-USDT", Definition: json.RawMessage(`{"type": "wss", "provider": "binance", "base": "btc", "quote": "usdt"}`), ConfigID: 1},
		{ID: 2, Name: "coinbase-wss-ADA-USDT", Definition: json.RawMessage(`{"type": "wss", "provider": "coinbase", "base": "ada", "quote": "usdt"}`), ConfigID: 2},
	}
	factory := func(context.Context, ...common.FetcherOption) (common.FetcherInterface, error) {
		return &stubFetcher{}, nil
	}
	cexFactories := map[string]func(context.Context, ...common.FetcherOption) (common.FetcherInterface, error){
		"binance":  factory,
		"coinbase": factory,
	}
	opts := []AppOption{WithSetFromConfig(false), WithFeeds(feeds), WithCexFactories(cexFactories)}

	ctx := context.Background()
	a := New()

	_ = a.Init(ctx, opts...) // dex init errors on unset URLs; cex fetchers already built
	require.Len(t, a.providers, 2)
	var first []common.FetcherInterface
	for _, p := range a.providers {
		first = append(first, p.fetcher)
	}

	old := &stubClient{}
	a.chainReader = &websocketchainreader.ChainReader{KaiaClient: old}

	_ = a.Init(ctx, opts...)
	require.Len(t, a.providers, 2)
	for _, p := range a.providers {
		for _, o := range first {
			assert.NotSame(t, o, p.fetcher, "stale fetcher kept after re-Init")
		}
	}
	assert.True(t, old.closed, "old chain reader not closed on re-Init")
	assert.Nil(t, a.chainReader)
}

// A feed whose provider has no registered factory (e.g. a removed exchange
// still in config) must be skipped without failing init of other providers.
func TestInitializeCexSkipsUnknownProvider(t *testing.T) {
	var created []string
	cexFactories := map[string]func(context.Context, ...common.FetcherOption) (common.FetcherInterface, error){
		"binance": func(context.Context, ...common.FetcherOption) (common.FetcherInterface, error) {
			created = append(created, "binance")
			return &stubFetcher{}, nil
		},
	}
	feeds := []common.Feed{
		{ID: 1, Name: "binance-wss-BTC-USDT", Definition: json.RawMessage(`{"type": "wss", "provider": "binance", "base": "btc", "quote": "usdt"}`), ConfigID: 1},
		{ID: 2, Name: "coinex-wss-BTC-USDT", Definition: json.RawMessage(`{"type": "wss", "provider": "coinex", "base": "btc", "quote": "usdt"}`), ConfigID: 2},
	}

	var logBuf bytes.Buffer
	prevLogger := log.Logger
	log.Logger = zerolog.New(&logBuf)
	t.Cleanup(func() { log.Logger = prevLogger })

	a := New()
	err := a.initializeCex(context.Background(), AppConfig{
		Feeds:        feeds,
		CexFactories: cexFactories,
		BufferSize:   1,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"binance"}, created)
	assert.Len(t, a.providers, 1)
	assert.Contains(t, logBuf.String(), `"provider":"coinex"`, "unknown provider not logged")
}

type blockingFetcher struct {
	runs  atomic.Int32
	exits chan struct{}
}

func (f *blockingFetcher) Run(ctx context.Context) {
	f.runs.Add(1)
	<-ctx.Done()
	f.exits <- struct{}{}
}

// Start must set cancel before returning and must not orphan a running run
// when called again (fetcher START while already running).
func TestAppStartIdempotentAndStoppable(t *testing.T) {
	fetcher := &blockingFetcher{exits: make(chan struct{}, 4)}
	app := &App{storeInterval: 10 * time.Millisecond, providers: map[providerKey]*provider{
		{name: "stub"}: {fetcher: fetcher},
	}}

	app.Start(context.Background())
	require.NotNil(t, app.cancel)
	app.Start(context.Background())

	app.Stop()
	assert.Nil(t, app.cancel)

	// every Run started must exit after a single Stop
	select {
	case <-fetcher.exits:
	case <-time.After(time.Second):
		t.Fatal("fetcher run not stopped")
	}
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(1), fetcher.runs.Load(), "second Start launched another run")
	assert.Len(t, fetcher.exits, 0, "orphaned run")
}

// One dead RPC endpoint must not fail the DEX setup, and with it a node's boot
// or config refresh.
func TestInitializeDexSurvivesUnreachableEndpoints(t *testing.T) {
	for _, k := range []string{"KAIA_WEBSOCKET_URL", "ETH_WEBSOCKET_URL", "BSC_WEBSOCKET_URL", "POLYGON_WEBSOCKET_URL"} {
		t.Setenv(k, "ws://127.0.0.1:1")
	}
	for _, k := range []string{"BASE_WEBSOCKET_URL", "ARBITRUM_WEBSOCKET_URL"} {
		t.Setenv(k, "")
	}

	a := New()
	require.NoError(t, a.initializeDex(context.Background(), AppConfig{}))
	require.NotNil(t, a.chainReader)
	a.Close()
}

// The per-chain last read metric follows the App that was started, not the one
// built last.
func TestStartActivatesChainReadMetric(t *testing.T) {
	for _, k := range []string{"KAIA_WEBSOCKET_URL", "ETH_WEBSOCKET_URL", "BSC_WEBSOCKET_URL", "POLYGON_WEBSOCKET_URL"} {
		t.Setenv(k, "ws://127.0.0.1:1")
	}
	for _, k := range []string{"BASE_WEBSOCKET_URL", "ARBITRUM_WEBSOCKET_URL"} {
		t.Setenv(k, "")
	}
	// leaves no series behind
	t.Cleanup(metrics.NewChainReads().Activate)

	build := func() *App {
		a := New()
		require.NoError(t, a.initializeDex(context.Background(), AppConfig{}))
		t.Cleanup(a.Close)
		return a
	}
	read := func(a *App, chain websocketchainreader.BlockchainType) {
		_, err := a.chainReader.ReadContractOnce(context.Background(), chain,
			"0x0000000000000000000000000000000000000001", "function value() external view returns (uint256)")
		require.Error(t, err)
	}
	chains := func() []string {
		families, err := prometheus.DefaultGatherer.Gather()
		require.NoError(t, err)
		var out []string
		for _, f := range families {
			if f.GetName() != metricnames.ChainLastReadTimestamp {
				continue
			}
			for _, m := range f.GetMetric() {
				out = append(out, m.GetLabel()[0].GetValue())
			}
		}
		return out
	}

	running := build()
	running.Start(context.Background())
	read(running, websocketchainreader.Ethereum)
	assert.Equal(t, []string{"ethereum"}, chains())

	// a refresh builds the next App while this one still runs
	next := build()
	read(next, websocketchainreader.BSC)
	read(running, websocketchainreader.Kaia)
	assert.Equal(t, []string{"ethereum", "kaia"}, chains())

	running.Close()
	next.Start(context.Background())
	read(next, websocketchainreader.BSC)
	assert.Equal(t, []string{"bsc"}, chains())
}
