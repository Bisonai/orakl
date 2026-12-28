package metrics

// Last successful contract read per chain, to notice an RPC endpoint that is
// unreachable or has silently stopped answering: the value's age grows.
//
// A chain reader is recreated on every fetcher refresh, so the times live here
// and outlive it. Only the chains the active reader has tried to read are
// emitted, and only that reader's reads count: a chain no feed uses any more
// disappears, and a late read of a replaced reader cannot bring it back.

import (
	"sync"
	"time"

	metricnames "bisonai.com/orakl/node/pkg/metrics/names"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	chainLastReadDesc = prometheus.NewDesc(metricnames.ChainLastReadTimestamp,
		"Unix time of the last successful contract read per chain (time of the first attempt if none succeeded yet)",
		[]string{metricnames.RPCChainLabel}, nil)

	chainReadMetrics = &chainReadCollector{times: map[string]time.Time{}}
)

func init() {
	prometheus.MustRegister(chainReadMetrics)
}

type chainReadCollector struct {
	mu     sync.Mutex
	active *ChainReads
	times  map[string]time.Time
}

// ChainReads records the contract reads of one chain reader. Nothing is
// recorded before Activate, or once another one is activated. The nil value
// records nothing.
type ChainReads struct {
	tried map[string]bool // guarded by chainReadMetrics.mu
}

func NewChainReads() *ChainReads {
	return &ChainReads{tried: map[string]bool{}}
}

// Activate makes r the source of the chain read series. Times of chains the
// replaced reader never tried are dropped, so that a chain which comes back
// into use later starts afresh.
func (r *ChainReads) Activate() {
	if r == nil {
		return
	}
	c := chainReadMetrics
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == r {
		return
	}
	for chain := range c.times {
		if c.active == nil || !c.active.tried[chain] {
			delete(c.times, chain)
		}
	}
	c.active = r
}

// Retain forgets the chains not in chains, e.g. once no feed uses them any
// more, so that their last read does not keep ageing.
func (r *ChainReads) Retain(chains map[string]bool) {
	if r == nil {
		return
	}
	c := chainReadMetrics
	c.mu.Lock()
	defer c.mu.Unlock()
	for chain := range r.tried {
		if chains[chain] {
			continue
		}
		delete(r.tried, chain)
		if c.active == r {
			delete(c.times, chain)
		}
	}
}

// Attempt records that a read of chain starts: a chain without a time gets
// this one, so that it ages even if no read ever succeeds.
func (r *ChainReads) Attempt(chain string) {
	r.record(chain, false)
}

// Success records a successful read of chain.
func (r *ChainReads) Success(chain string) {
	r.record(chain, true)
}

func (r *ChainReads) record(chain string, success bool) {
	if r == nil {
		return
	}
	c := chainReadMetrics
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active != r {
		return
	}
	r.tried[chain] = true
	if _, ok := c.times[chain]; success || !ok {
		c.times[chain] = time.Now()
	}
}

func (c *chainReadCollector) Describe(ch chan<- *prometheus.Desc) { ch <- chainLastReadDesc }

func (c *chainReadCollector) Collect(ch chan<- prometheus.Metric) {
	for chain, t := range c.snapshot() {
		ch <- prometheus.MustNewConstMetric(chainLastReadDesc, prometheus.GaugeValue, unixSeconds(t), chain)
	}
}

func (c *chainReadCollector) snapshot() map[string]time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil {
		return nil
	}
	times := make(map[string]time.Time, len(c.active.tried))
	for chain := range c.active.tried {
		times[chain] = c.times[chain]
	}
	return times
}
