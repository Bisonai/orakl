package dal

import (
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/wss"
)

const (
	DefaultDalCheckInterval = 10 * time.Second

	RestTimeout = 10 * time.Second

	wsWriteTimeout = 5 * time.Second
)

var (
	// resubscribeInterval is how often silent symbols are subscribed again
	// (var so tests can shrink it).
	resubscribeInterval = time.Minute
	wsInactivityTimeout = wss.DefaultInactivityTimeout

	updateTimes = newUpdateTimes(apiV2)
)

type Config struct {
	Name           string `json:"name"`
	SubmitInterval *int   `json:"submitInterval"`
	Offchain       bool   `json:"offchain"`
}

// IsOffchain reports whether the config is not served by the DAL (see configfetch.Onchain).
func (c Config) IsOffchain() bool { return c.Offchain }

type OutgoingSubmissionData struct {
	Symbol        string `json:"symbol"`
	Value         string `json:"value"`
	AggregateTime string `json:"aggregateTime"`
	Proof         string `json:"proof"`
	FeedHash      string `json:"feedHash"`
	Decimals      string `json:"decimals"`
}

type UpdateTimes struct {
	api         string // metric label
	lastUpdates map[string]time.Time
	mu          sync.RWMutex
}

func newUpdateTimes(api string) *UpdateTimes {
	return &UpdateTimes{api: api, lastUpdates: make(map[string]time.Time)}
}

// feedsResponseV2 is the body of GET /v2/feeds.
type feedsResponseV2 struct {
	Data []feedV2 `json:"data"`
}

type feedV2 struct {
	Symbol        string `json:"symbol"`
	Value         string `json:"value"`
	AggregateTime string `json:"aggregateTime"`
	Proof         string `json:"proof"`
	FeedHash      string `json:"feedHash"`
	Decimals      *int   `json:"decimals"`
}
