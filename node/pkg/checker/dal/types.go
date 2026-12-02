package dal

import (
	"sync"
	"time"
)

const (
	DefaultDalCheckInterval = 10 * time.Second

	RestTimeout = 10 * time.Second
)

var (
	updateTimesV1 = newUpdateTimes(apiV1)
	updateTimesV2 = newUpdateTimes(apiV2)
)

type WsResponse struct {
	Symbol        string `json:"symbol"`
	AggregateTime string `json:"aggregateTime"`
}

type Subscription struct {
	Method string   `json:"method"`
	Params []string `json:"params"`
}

type Config struct {
	Name           string `json:"name"`
	SubmitInterval *int   `json:"submitInterval"`
}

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
	// lastAggregates is the newest aggregateTime (unix ms) pushed per symbol
	lastAggregates map[string]int64
	mu             sync.RWMutex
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
