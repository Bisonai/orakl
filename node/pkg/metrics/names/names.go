// Package names holds node metric names shared with readers (sentinel) without
// registering the node's collectors in the reader's process.
package names

const (
	LocalAggregateValue      = "orakl_node_local_aggregate_value"
	LocalAggregateTimestamp  = "orakl_node_local_aggregate_timestamp_seconds"
	GlobalAggregateValue     = "orakl_node_global_aggregate_value"
	GlobalAggregateRound     = "orakl_node_global_aggregate_round"
	GlobalAggregateTimestamp = "orakl_node_global_aggregate_timestamp_seconds"

	FeedValue     = "orakl_node_feed_value"
	FeedTimestamp = "orakl_node_feed_timestamp_seconds"
	FeedVolume    = "orakl_node_feed_volume"
	// Best bid/ask and book time per feed, for providers that stream a book.
	FeedBid           = "orakl_node_feed_bid"
	FeedAsk           = "orakl_node_feed_ask"
	FeedBookTimestamp = "orakl_node_feed_book_timestamp_seconds"
	// Present only while a feed is excluded from its local aggregate.
	FeedExcludedSince = "orakl_node_feed_excluded_since_timestamp_seconds"

	P2PPublishedMessages = "orakl_node_p2p_published_messages_total"
	P2PPublishedBytes    = "orakl_node_p2p_published_bytes_total"
	P2PPeerConnects      = "orakl_node_p2p_peer_connects_total"
	P2PPeerDisconnects   = "orakl_node_p2p_peer_disconnects_total"
	P2PDroppedRPCs       = "orakl_node_p2p_dropped_rpcs_total"
	P2PDroppedMessages   = "orakl_node_p2p_dropped_messages_total"
	P2PRejectedMessages  = "orakl_node_p2p_rejected_messages_total"
	P2PLinkRepairs       = "orakl_node_p2p_link_repairs_total"
	P2PPeersMissing      = "orakl_node_p2p_peers_missing_topics"
	P2PPeersDuplicate    = "orakl_node_p2p_peers_duplicate_connections"

	RaftLeaderSilence       = "orakl_node_raft_leader_silence_seconds"
	RaftLeaderChangeSilence = "orakl_node_raft_leader_change_silence_seconds"
	RaftElectionsStarted    = "orakl_node_raft_elections_started_total"
	RaftHeartbeatsSkipped   = "orakl_node_raft_heartbeats_skipped_total"

	ReporterSubmissions     = "orakl_node_reporter_submissions_total"
	ReporterResults         = "orakl_node_reporter_submission_results_total"
	ReporterDelegatorErrors = "orakl_node_reporter_delegator_errors_total"
	ReporterUp              = "orakl_node_reporter_up"
	ReporterReplacements    = "orakl_node_reporter_replacements_total"
	ReporterStepDuration    = "orakl_node_reporter_submission_step_duration_seconds"
	ReporterPriceAge        = "orakl_node_reporter_submission_price_age_seconds"
	ReporterPrices          = "orakl_node_reporter_prices_total"

	SignerRotationFailures = "orakl_node_signer_rotation_failures_total"

	// 1 per loaded config, labelled with its category (crypto/fx/equity, or
	// "unknown"); join on name to select e.g. FX pairs in rules/dashboards.
	ConfigInfo = "orakl_node_config_info"

	ProxyFailovers = "orakl_node_proxy_failovers_total"
	ProxyCurrent   = "orakl_node_proxy_current"

	ChainLastReadTimestamp = "orakl_node_chain_last_read_timestamp_seconds"

	NameLabel     = "name"
	ConfigLabel   = "config"
	FeedLabel     = "feed"
	TypeLabel     = "type"
	ReasonLabel   = "reason"
	CategoryLabel = "category"
	PeerTypeLabel = "peer_type"
	KindLabel     = "kind"
	PathLabel     = "path"
	PurposeLabel  = "purpose"
	ResultLabel   = "result"
	PoolLabel     = "pool"
	ProxyLabel    = "proxy"
	StepLabel     = "step"
	// not "chain": that is commonly the network's external label in
	// Prometheus, which a metric label of the same name would override
	RPCChainLabel = "rpc_chain"
)
