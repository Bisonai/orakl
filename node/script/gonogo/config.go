package main

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	// settle skips the first minute after the restart (warm-up, raft join).
	settle = 60 * time.Second
	// compareWindow is the length of the before/after comparison windows.
	compareWindow = 5 * time.Minute
	// minAfter is how long after the deploy the after window becomes usable:
	// settle + one full comparison window.
	minAfter = settle + compareWindow
	// rolloutSlack groups starts that belong to the same rollout: a target that
	// started within this long before the latest start was restarted by it.
	rolloutSlack = 10 * time.Minute
	// maxWaits bounds --wait: a target that keeps restarting fails.
	maxWaits = 3
	// maxCounterWindow caps the "after deploy" counter range so a rerun long
	// after the deploy does not charge old, unrelated errors to it.
	maxCounterWindow = time.Hour

	localAggFresh   = 60.0  // seconds
	onchainFresh    = 120.0 // seconds
	sentinelPollAge = 120.0 // seconds
	intervalDropMax = 0.10
	cpuThrottleMax  = 0.10
	// minElectionsWarn keeps a single election after a quiet baseline from
	// counting as a doubled rate.
	minElectionsWarn = 3.0
)

type netDefaults struct {
	Context  string
	NodeJobs []string
}

var nets = map[string]netDefaults{
	"kairos":  {Context: "orakl-baobab-admin@bisonai", NodeJobs: []string{"orakl-node", "orakl-node-2"}},
	"mainnet": {Context: "orakl-cypress-admin@bisonai", NodeJobs: []string{"orakl-node", "orakl-node-kf"}},
}

// versionSource is where a service's /version JSON can be read without
// Prometheus: a public HTTPS URL or a Kubernetes service-proxy path.
type versionSource struct {
	URL      string // https://...
	KubePath string // /api/v1/namespaces/.../proxy/...
}

func (s versionSource) String() string {
	if s.URL != "" {
		return s.URL
	}
	return "kubectl get --raw " + s.KubePath
}

type serviceDef struct {
	Binary  string
	Jobs    map[string][]string // net -> Prometheus jobs; none = not scraped
	Version map[string]versionSource
}

var services = map[string]serviceDef{
	"dal": {
		Binary: "dal",
		Jobs:   map[string][]string{"kairos": {"orakl-dal"}, "mainnet": {"orakl-dal"}},
		Version: map[string]versionSource{
			"kairos":  {URL: "https://dal.kairos.orakl.network/version"},
			"mainnet": {URL: "https://dal.mainnet.orakl.network/version"},
		},
	},
	"delegator": {
		Binary: "delegator",
		Jobs:   map[string][]string{"kairos": {"orakl/orakl-delegator"}, "mainnet": {"orakl-delegator"}},
		Version: map[string]versionSource{
			"kairos":  {KubePath: "/api/v1/namespaces/orakl/services/orakl-delegator:80/proxy/api/v1/version"},
			"mainnet": {URL: "https://delegator.mainnet.orakl.network/api/v1/version"},
		},
	},
	"sentinel": {
		Binary: "sentinel",
		Jobs:   map[string][]string{"kairos": {"orakl/orakl-sentinel"}, "mainnet": {"orakl/orakl-sentinel"}},
	},
	"boot-api": {
		// boot-api exports no metrics; kairos serves /api/v1/version through the
		// cluster, mainnet (KakaoCloud) has no endpoint reachable from here.
		Binary: "boot-api",
		Version: map[string]versionSource{
			"kairos": {KubePath: "/api/v1/namespaces/orakl/services/orakl-boot-api:5050/proxy/api/v1/version"},
		},
	},
}

type options struct {
	Net       string
	Service   string
	Version   string
	Context   string
	Jobs      []string
	PromProxy string
	JSON      bool
	Wait      bool
	Record    string
}

func (o *options) validate() error {
	d, ok := nets[o.Net]
	if !ok {
		return fmt.Errorf("--net must be kairos or mainnet, got %q", o.Net)
	}
	if o.Service != "node" {
		if _, ok := services[o.Service]; !ok {
			return fmt.Errorf("--service must be node, dal, delegator, sentinel or boot-api, got %q", o.Service)
		}
	}
	if o.Context == "" {
		o.Context = d.Context
	}
	if len(o.Jobs) == 0 {
		if o.Service == "node" {
			o.Jobs = d.NodeJobs
		} else {
			o.Jobs = services[o.Service].Jobs[o.Net]
		}
	}
	return nil
}

func (o options) binary() string {
	if o.Service == "node" {
		return "node"
	}
	return services[o.Service].Binary
}

// jobMatcher returns a PromQL label matcher selecting exactly the given jobs.
func jobMatcher(jobs []string) string {
	quoted := make([]string, len(jobs))
	for i, j := range jobs {
		quoted[i] = regexp.QuoteMeta(j)
	}
	return fmt.Sprintf(`job=~"%s"`, strings.ReplaceAll(strings.Join(quoted, "|"), `\`, `\\`))
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
