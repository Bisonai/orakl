package reporter

import (
	"context"
	"sync"
	"time"

	"bisonai.com/orakl/node/pkg/chain/helper"
	"bisonai.com/orakl/node/pkg/common/types"
	"bisonai.com/orakl/node/pkg/wss"
	"github.com/kaiachain/kaia/common"
)

const (
	SUBMIT_WITH_PROOFS    = "submit(bytes32[] calldata _feedHashes, int256[] calldata _answers, uint256[] calldata _timestamps, bytes[] calldata _proofs)"
	GET_ONCHAIN_WHITELIST = "getAllOracles() public view returns (address[] memory)"

	GET_REPORTER_CONFIGS = `SELECT name, id, submit_interval, aggregate_interval FROM configs;`

	MAX_REPORT_BATCH_SIZE = 50
	DEVIATION_INTERVAL    = 2000

	DEVIATION_ABSOLUTE_THRESHOLD = 0.1
	DECIMALS                     = 8

	MAX_DEVIATION_THRESHOLD = 0.01
	MIN_DEVIATION_THRESHOLD = 0.05
	MIN_INTERVAL            = 15
	MAX_INTERVAL            = 3600
)

type GlobalAggregate = types.GlobalAggregate

type Config struct {
	Name           string `json:"name"`
	SubmitInterval *int   `json:"submitInterval"`
}

type App struct {
	Reporters []*Reporter

	WsHelper               *wss.WebsocketHelper
	LatestDataMap          *sync.Map // map[symbol]SubmissionData
	LatestSubmittedDataMap *sync.Map // map[symbol]int64

	latestMu sync.Mutex // serializes HandleWsMessage's newest-wins store

	// mu guards the fields below and Reporters/WsHelper on config reload.
	mu        sync.Mutex
	deps      reporterDeps
	groups    map[int]*Reporter // regular reporters by submit interval (ms)
	deviation *Reporter
	pairs     map[string]int // applied pair -> submit interval (ms)
	configs   []Config       // applied bundle
	wsCancel  context.CancelFunc

	// local is set when the reporter runs inside the node (NewNodeApp): data
	// comes from Ingest instead of DAL. nil: standalone reporter.
	local *localSource
}

// reporterDeps is what every reporter shares; built once, kept across reloads
// (one chain helper, so one nonce manager).
type reporterDeps struct {
	contractAddress string
	whitelist       []common.Address
	chainHelper     *helper.ChainHelper
	dalRestEndpoint string
	dalWsEndpoint   string
	dalApiKey       string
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
	DalApiKey              string
	DalRestEndpoint        string
	KaiaHelper             *helper.ChainHelper
	LatestDataMap          *sync.Map // map[symbol]SubmissionData
	LatestSubmittedDataMap *sync.Map // map[symbol]int64
	Local                  *localSource
}

type ReporterOption func(*ReporterConfig)

// dalSubscribe is a DAL API v2 /v2/ws SUBSCRIBE request.
type dalSubscribe struct {
	ID     int      `json:"id"`
	Method string   `json:"method"`
	Params []string `json:"params"`
}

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

func WithDalRestEndpoint(endpoint string) ReporterOption {
	return func(c *ReporterConfig) {
		c.DalRestEndpoint = endpoint
	}
}

type Reporter struct {
	DalRestEndpoint    string
	KaiaHelper         *helper.ChainHelper
	Pairs              []string
	SubmissionInterval time.Duration
	CachedWhitelist    []common.Address

	contractAddress    string
	deviationThreshold float64

	local *localSource // nil: data from DAL
	// in-node regular reporter: its reports gate the node's health
	trackHealth bool

	LatestDataMap          *sync.Map
	LatestSubmittedDataMap *sync.Map
	Job                    func() error

	pairsMu  sync.RWMutex // guards Pairs (replaced on config reload)
	stop     chan struct{}
	stopOnce sync.Once
}

// dalFeedsResponse is the body of DAL API v2 GET /v2/feeds; feed objects also
// carry a numeric decimals, unused here.
type dalFeedsResponse struct {
	Data []RawSubmissionData `json:"data"`
}

type RawSubmissionData struct {
	Symbol        string `json:"symbol"`
	Value         string `json:"value"`
	AggregateTime string `json:"aggregateTime"`
	Proof         string `json:"proof"`
	FeedHash      string `json:"feedHash"`
}
type SubmissionData struct {
	Symbol        string   `json:"symbol"`
	Value         int64    `json:"value"`
	AggregateTime int64    `json:"aggregateTime"`
	Proof         []byte   `json:"proof"`
	FeedHash      [32]byte `json:"feedHash"`
}
