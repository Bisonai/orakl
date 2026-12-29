package metrics

// Counters of p2p messages published by this node, by message type. Bytes are
// encoded payload only: no signature, framing or packet overhead, no per-peer
// fan-out, and no messages relayed for other nodes. A message counts once
// pubsub accepts it for publishing; it may still be dropped or have no peers.

import (
	metricnames "bisonai.com/orakl/node/pkg/metrics/names"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	// P2PPeerTypeOracle is a peer that advertises gossipsub, as every node does.
	P2PPeerTypeOracle = "oracle"
	// P2PPeerTypeBoot is an identified peer without gossipsub: the boot API host
	// is the only such host the repo runs.
	P2PPeerTypeBoot = "boot"
	// P2PPeerTypeUnknown is a peer that closed without identify ever completing,
	// counted as a connect and a disconnect at that moment.
	P2PPeerTypeUnknown = "unknown"
)

var (
	p2pPublishedMessages = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: metricnames.P2PPublishedMessages,
		Help: "P2P messages accepted for publishing by this node, by message type",
	}, []string{metricnames.TypeLabel})
	p2pPublishedBytes = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: metricnames.P2PPublishedBytes,
		Help: "Encoded payload bytes of P2P messages accepted for publishing by this node, by message type",
	}, []string{metricnames.TypeLabel})

	p2pPeerConnects = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: metricnames.P2PPeerConnects,
		Help: "P2P peers that went from no connection to connected, by peer type",
	}, []string{metricnames.PeerTypeLabel})
	p2pPeerDisconnects = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: metricnames.P2PPeerDisconnects,
		Help: "P2P peers whose last connection closed, by peer type",
	}, []string{metricnames.PeerTypeLabel})

	p2pDroppedRPCs = promauto.NewCounter(prometheus.CounterOpts{
		Name: metricnames.P2PDroppedRPCs,
		Help: "Outbound pubsub RPCs dropped before sending, mostly because the peer's outbound queue was full",
	})
	p2pDroppedMessages = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: metricnames.P2PDroppedMessages,
		Help: "Items inside dropped outbound pubsub RPCs, by kind: published messages, subscription changes, control messages",
	}, []string{metricnames.KindLabel})
	p2pRejectedMessages = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: metricnames.P2PRejectedMessages,
		Help: "Received raft and aggregator messages this node didn't act on because of an implausible author, round or timestamp, by reason",
	}, []string{metricnames.ReasonLabel})
)

// Reasons a received message is rejected.
const (
	// SentFrom isn't the signed author
	P2PRejectedReasonAuthor = "author"
	// a round no feed can have reached yet
	P2PRejectedReasonRound = "round"
	// price data or a proof for a round too far from the current one; a few are
	// normal while a node catches up
	P2PRejectedReasonRoundWindow = "round_window"
	// a price fix stamped in the future
	P2PRejectedReasonTimestamp = "timestamp"
)

var (
	p2pLinkRepairs = promauto.NewCounter(prometheus.CounterOpts{
		Name: metricnames.P2PLinkRepairs,
		Help: "Connections to a peer replaced because the connected peer was missing from this node's topics",
	})
	p2pPeersMissingTopics = promauto.NewGauge(prometheus.GaugeOpts{
		Name: metricnames.P2PPeersMissing,
		Help: "Connected oracle peers now missing from most of this node's topics",
	})
	p2pPeersDuplicateConns = promauto.NewGauge(prometheus.GaugeOpts{
		Name: metricnames.P2PPeersDuplicate,
		Help: "Peers with more than one connection to this node",
	})
)

// Kinds of items inside a dropped outbound pubsub RPC.
const (
	P2PDroppedKindPublish      = "publish"
	P2PDroppedKindSubscription = "subscription"
	P2PDroppedKindControl      = "control"
)

func init() {
	// exported at 0, so the first event shows up in rate() and increase()
	for _, peerType := range []string{P2PPeerTypeOracle, P2PPeerTypeBoot, P2PPeerTypeUnknown} {
		p2pPeerConnects.WithLabelValues(peerType)
		p2pPeerDisconnects.WithLabelValues(peerType)
	}
	for _, kind := range []string{P2PDroppedKindPublish, P2PDroppedKindSubscription, P2PDroppedKindControl} {
		p2pDroppedMessages.WithLabelValues(kind)
	}
	for _, reason := range []string{P2PRejectedReasonAuthor, P2PRejectedReasonRound, P2PRejectedReasonRoundWindow, P2PRejectedReasonTimestamp} {
		p2pRejectedMessages.WithLabelValues(reason)
	}
}

// RecordP2PDroppedRPC counts one dropped outbound RPC and the items it carried:
// published messages, subscription changes and control messages (graft, prune,
// ihave, iwant, idontwant).
func RecordP2PDroppedRPC(publish, subscriptions, control int) {
	p2pDroppedRPCs.Inc()
	if publish > 0 {
		p2pDroppedMessages.WithLabelValues(P2PDroppedKindPublish).Add(float64(publish))
	}
	if subscriptions > 0 {
		p2pDroppedMessages.WithLabelValues(P2PDroppedKindSubscription).Add(float64(subscriptions))
	}
	if control > 0 {
		p2pDroppedMessages.WithLabelValues(P2PDroppedKindControl).Add(float64(control))
	}
}

// RecordP2PRejected counts one received message rejected for reason.
func RecordP2PRejected(reason string) { p2pRejectedMessages.WithLabelValues(reason).Inc() }

// RecordP2PLinkRepair counts one peer reconnected to repair a one-way link.
func RecordP2PLinkRepair() { p2pLinkRepairs.Inc() }

// SetP2PPeersMissingTopics sets how many connected peers are missing from topics.
func SetP2PPeersMissingTopics(n int) { p2pPeersMissingTopics.Set(float64(n)) }

// SetP2PPeersDuplicateConns sets how many peers have more than one connection.
func SetP2PPeersDuplicateConns(n int) { p2pPeersDuplicateConns.Set(float64(n)) }

// RecordP2PPeerConnect counts one peer going from no connection to connected.
func RecordP2PPeerConnect(peerType string) {
	p2pPeerConnects.WithLabelValues(peerType).Inc()
}

// RecordP2PPeerDisconnect counts one peer losing its last connection.
func RecordP2PPeerDisconnect(peerType string) {
	p2pPeerDisconnects.WithLabelValues(peerType).Inc()
}

// RecordP2PPublished counts one message of msgType accepted for publishing with
// an encoded payload of size bytes.
func RecordP2PPublished(msgType string, size int) {
	p2pPublishedMessages.WithLabelValues(msgType).Inc()
	p2pPublishedBytes.WithLabelValues(msgType).Add(float64(size))
}
