package reporter

import (
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/chain/helper"
	"bisonai.com/orakl/node/pkg/common/types"
	"github.com/kaiachain/kaia/common"
)

const (
	SUBMIT_WITH_PROOFS    = "submit(bytes32[] calldata _feedHashes, int256[] calldata _answers, uint256[] calldata _timestamps, bytes[] calldata _proofs)"
	GET_ONCHAIN_WHITELIST = "getAllOracles() public view returns (address[] memory)"

	GET_REPORTER_CONFIGS = `SELECT name, id, submit_interval, aggregate_interval FROM configs;`

	MAX_REPORT_BATCH_SIZE = 50
	DEVIATION_INTERVAL    = 2000

	DEVIATION_ABSOLUTE_THRESHOLD = 0.1
	// DEFAULT_DEVIATION_THRESHOLD is used for a pair without a valid
	// deviationThreshold in its config (ratio, 0.05 = 5%).
	DEFAULT_DEVIATION_THRESHOLD = 0.05
	// Accepted deviationThreshold range: lower would submit on nearly every
	// tick, higher is likely percent written as ratio (0.5 for 0.5%).
	LOWEST_DEVIATION_THRESHOLD  = 0.0005
	HIGHEST_DEVIATION_THRESHOLD = 0.1
	DECIMALS                    = 8

	MAX_DEVIATION_THRESHOLD = 0.01
	MIN_DEVIATION_THRESHOLD = 0.05
	MIN_INTERVAL            = 15
	MAX_INTERVAL            = 3600
)

type GlobalAggregate = types.GlobalAggregate

type Config struct {
	Name           string `json:"name"`
	SubmitInterval *int   `json:"submitInterval"`
	// DeviationThreshold is the price move since the last submission that
	// triggers one before the next interval (ratio, 0.01 = 1%).
	DeviationThreshold *float64 `json:"deviationThreshold"`
	Offchain           bool     `json:"offchain"`
}

// IsOffchain reports whether the config is not submitted (see configfetch.Onchain).
func (c Config) IsOffchain() bool { return c.Offchain }

type App struct {
	Reporters []*Reporter

	LatestDataMap          *sync.Map // map[symbol]SubmissionData
	LatestSubmittedDataMap *sync.Map // map[symbol]int64

	latestMu sync.Mutex // serializes Ingest's newest-wins store

	// mu guards the fields below and Reporters on config reload.
	mu        sync.Mutex
	deps      reporterDeps
	groups    map[int]*Reporter // regular reporters by submit interval (ms)
	deviation *Reporter
	pairs     map[string]pairSettings // applied settings by pair

	// local holds the node's own data (Ingest) and leadership.
	local *localSource
}

// reporterDeps is what every reporter shares; built once, kept across reloads
// (one chain helper, so one nonce manager).
type reporterDeps struct {
	contractAddress string
	whitelist       []common.Address
	chainHelper     *helper.ChainHelper
}

type JobType int

const (
	ReportJob JobType = iota
	DeviationJob
)

type ReporterConfig struct {
	Configs                []Config
	Interval               int
	ContractAddress        string
	CachedWhitelist        []common.Address
	JobType                JobType
	KaiaHelper             *helper.ChainHelper
	LatestDataMap          *sync.Map // map[symbol]SubmissionData
	LatestSubmittedDataMap *sync.Map // map[symbol]int64
	Local                  *localSource
}

type ReporterOption func(*ReporterConfig)

func WithConfigs(configs []Config) ReporterOption {
	return func(c *ReporterConfig) {
		c.Configs = configs
	}
}

func WithInterval(interval int) ReporterOption {
	return func(c *ReporterConfig) {
		c.Interval = interval
	}
}

func WithContractAddress(address string) ReporterOption {
	return func(c *ReporterConfig) {
		c.ContractAddress = address
	}
}

func WithCachedWhitelist(whitelist []common.Address) ReporterOption {
	return func(c *ReporterConfig) {
		c.CachedWhitelist = whitelist
	}
}

func WithJobType(jobType JobType) ReporterOption {
	return func(c *ReporterConfig) {
		c.JobType = jobType
	}
}

func WithKaiaHelper(chainHelper *helper.ChainHelper) ReporterOption {
	return func(c *ReporterConfig) {
		c.KaiaHelper = chainHelper
	}
}

func WithLatestDataMap(latestDataMap *sync.Map) ReporterOption {
	return func(c *ReporterConfig) {
		c.LatestDataMap = latestDataMap
	}
}

func WithLatestSubmittedDataMap(latestSubmittedDataMap *sync.Map) ReporterOption {
	return func(c *ReporterConfig) {
		c.LatestSubmittedDataMap = latestSubmittedDataMap
	}
}

func withLocalSource(local *localSource) ReporterOption {
	return func(c *ReporterConfig) {
		c.Local = local
	}
}

type Reporter struct {
	KaiaHelper         *helper.ChainHelper
	Pairs              []string
	SubmissionInterval time.Duration
	CachedWhitelist    []common.Address

	contractAddress string

	local *localSource
	// in-node regular reporter: its reports gate the node's health
	trackHealth bool

	LatestDataMap          *sync.Map
	LatestSubmittedDataMap *sync.Map
	Job                    func() error

	// deviationThresholds by pair, set on the deviation reporter only
	deviationThresholds map[string]float64

	pairsMu  sync.RWMutex // guards Pairs and deviationThresholds (replaced on config reload)
	stop     chan struct{}
	stopOnce sync.Once
}

type SubmissionData struct {
	Symbol        string   `json:"symbol"`
	Value         int64    `json:"value"`
	AggregateTime int64    `json:"aggregateTime"`
	Proof         []byte   `json:"proof"`
	FeedHash      [32]byte `json:"feedHash"`
}
