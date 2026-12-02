package common

import (
	"encoding/json"
	"strconv"
)

type OutgoingSubmissionData struct {
	Symbol        string `json:"symbol"`
	Value         string `json:"value"`
	AggregateTime string `json:"aggregateTime"`
	Proof         string `json:"proof"`
	FeedHash      string `json:"feedHash"`
	Decimals      string `json:"decimals"`
}

// FeedV2 is one feed as served by the v2 API: OutgoingSubmissionData with
// decimals as a number.
type FeedV2 struct {
	Symbol        string `json:"symbol"`
	Value         string `json:"value"`
	AggregateTime string `json:"aggregateTime"`
	Proof         string `json:"proof"`
	FeedHash      string `json:"feedHash"`
	Decimals      int    `json:"decimals"`
}

// ToV2 converts d for the v2 API. Decimals are always numeric in practice; a
// malformed value is served as 0.
func (d *OutgoingSubmissionData) ToV2() FeedV2 {
	decimals, _ := strconv.Atoi(d.Decimals)
	return FeedV2{
		Symbol:        d.Symbol,
		Value:         d.Value,
		AggregateTime: d.AggregateTime,
		Proof:         d.Proof,
		FeedHash:      d.FeedHash,
		Decimals:      decimals,
	}
}

// WS v2 events.
const (
	EventSnapshot = "snapshot"
	EventUpdate   = "update"
)

// EventV2 is a v2 WebSocket data message.
type EventV2 struct {
	Event string `json:"event"`
	Data  FeedV2 `json:"data"`
}

// ErrorV2 is the v2 error object, in REST bodies and WebSocket replies.
type ErrorV2 struct {
	Code    string   `json:"code"`
	Message string   `json:"message"`
	Symbols []string `json:"symbols,omitempty"`
}

// ReplyV2 answers one v2 WebSocket request. ID echoes the request id (null if
// absent); exactly one of Result and Error is set.
type ReplyV2 struct {
	ID     json.RawMessage `json:"id"`
	Result any             `json:"result,omitempty"`
	Error  *ErrorV2        `json:"error,omitempty"`
}
