package price

import (
	"math"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"
)

type baseAndQuote struct {
	base, quote string
}

func (b *baseAndQuote) toBinanceSymbol() string {
	return strings.ToUpper(b.base + b.quote)
}

type dalResponse struct {
	Symbol, Value, Decimals string
}

// dalFeedsResponseV2 is the body of DAL GET /v2/feeds (decimals is a number).
type dalFeedsResponseV2 struct {
	Data []struct {
		Symbol   string `json:"symbol"`
		Value    string `json:"value"`
		Decimals int    `json:"decimals"`
	} `json:"data"`
}

func (r dalFeedsResponseV2) tickers() []dalResponse {
	out := make([]dalResponse, len(r.Data))
	for i, d := range r.Data {
		out[i] = dalResponse{Symbol: d.Symbol, Value: d.Value, Decimals: strconv.Itoa(d.Decimals)}
	}
	return out
}

// /api/v3/ticker/bookTicker element
type binanceResponse struct {
	Symbol   string `json:"symbol"`
	BidPrice string `json:"bidPrice"`
	AskPrice string `json:"askPrice"`
}

type App struct {
	dalApiKey          string
	trackingPairs      map[baseAndQuote]struct{}
	priceDiffThreshold float64
	// proxies for the Binance request (PROXIES env, random per request); none = direct
	proxies []string
}

type Option func(*App)

func WithDalApiKey(apiKey string) Option {
	return func(a *App) {
		a.dalApiKey = apiKey
	}
}

func WithTrackingPairs(pairs []string) Option {
	return func(a *App) {
		for _, p := range pairs {
			splitted := strings.Split(p, "-")
			if len(splitted) != 2 {
				continue
			}
			a.trackingPairs[baseAndQuote{base: splitted[0], quote: splitted[1]}] = struct{}{}
		}
	}
}

func WithpriceDiffThreshold(threshold float64) Option {
	return func(a *App) {
		if threshold == 0 {
			return
		}
		a.priceDiffThreshold = threshold
	}
}

// ParseThreshold parses PRICE_DIFF_THRESHOLD. Unset or 0 means the default; an
// invalid or negative value falls back to it with a warning.
func ParseThreshold(raw string) float64 {
	if raw == "" {
		return defaultPriceDiffThreshold
	}
	threshold, err := strconv.ParseFloat(raw, 64)
	if err != nil || threshold < 0 || math.IsNaN(threshold) || math.IsInf(threshold, 0) {
		log.Warn().Str("value", raw).Float64("default", defaultPriceDiffThreshold).Msg("invalid price diff threshold, using default")
		return defaultPriceDiffThreshold
	}
	if threshold == 0 {
		return defaultPriceDiffThreshold
	}
	return threshold
}
