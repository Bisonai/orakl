package apiv2

import (
	"net/http"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/dal/collector"
	"bisonai.com/orakl/node/pkg/dal/history"
	"bisonai.com/orakl/node/pkg/dal/hub"
	"bisonai.com/orakl/node/pkg/dal/utils/keycache"
	"bisonai.com/orakl/node/pkg/dal/utils/keystore"
)

type BulkResponse struct {
	Symbols        []string `json:"symbols"`
	Values         []string `json:"values"`
	AggregateTimes []string `json:"aggregateTimes"`
	Proofs         []string `json:"proofs"`
	FeedHashes     []string `json:"feedHashes"`
	Decimals       []string `json:"decimals"`
}

type ServerV2 struct {
	collector *collector.Collector
	hub       *hub.Hub
	keyCache  *keycache.KeyCache
	keyStore  *keystore.Store
	history   *history.Store
	// historyCache serves repeated /history requests from memory
	historyCache *historyCache
	mux          *http.ServeMux
	// websocket keepalive; set before serving
	pingInterval time.Duration
	pingTimeout  time.Duration
	// open websocket connections per API key, limited to wsMaxPerKey (0 = no limit)
	wsMaxPerKey int
	wsMu        sync.Mutex
	wsConns     map[string]int
}

// DefaultWSMaxConnectionsPerKey is the websocket connection limit per API key
// unless WithWSMaxConnectionsPerKey sets another.
const DefaultWSMaxConnectionsPerKey = 10

type ServerV2Config struct {
	Port      string
	Collector *collector.Collector
	Hub       *hub.Hub
	KeyCache  *keycache.KeyCache
	KeyStore  *keystore.Store
	History   *history.Store
	// nil = DefaultWSMaxConnectionsPerKey
	WSMaxConnectionsPerKey *int
}

type ServerV2Option func(*ServerV2Config)

func WithPort(port string) ServerV2Option {
	return func(config *ServerV2Config) {
		config.Port = port
	}
}

func WithCollector(c *collector.Collector) ServerV2Option {
	return func(config *ServerV2Config) {
		config.Collector = c
	}
}

func WithHub(h *hub.Hub) ServerV2Option {
	return func(config *ServerV2Config) {
		config.Hub = h
	}
}

func WithKeyStore(k *keystore.Store) ServerV2Option {
	return func(config *ServerV2Config) {
		config.KeyStore = k
	}
}

func WithKeyCache(k *keycache.KeyCache) ServerV2Option {
	return func(config *ServerV2Config) {
		config.KeyCache = k
	}
}

// WithHistory serves /history from h; without it the routes answer 503.
func WithHistory(h *history.Store) ServerV2Option {
	return func(config *ServerV2Config) {
		config.History = h
	}
}

// WithWSMaxConnectionsPerKey limits concurrent websocket connections per API
// key; 0 disables the limit.
func WithWSMaxConnectionsPerKey(n int) ServerV2Option {
	return func(config *ServerV2Config) {
		config.WSMaxConnectionsPerKey = &n
	}
}
