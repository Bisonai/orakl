package main

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"
)

// Windows holds the deploy time and the evaluation windows derived from it.
type Windows struct {
	Now      time.Time
	Deploy   time.Time            // latest start across targets
	Earliest time.Time            // earliest start that belongs to this rollout
	Starts   map[string]time.Time // job -> latest process start
	Rollout  []string             // jobs restarted by this rollout
	Stale    []string             // jobs not restarted by this rollout
	// AfterStart..Now is the after window; BeforeAt ends the before window.
	AfterStart time.Time
	BeforeAt   time.Time
}

// ReadyAt is the earliest time the after window holds a full comparison window.
func (w Windows) ReadyAt() time.Time { return w.Deploy.Add(minAfter) }

func (w Windows) TooEarly() bool { return w.Now.Before(w.ReadyAt()) }

// CounterStart is where the "after deploy" counters start: 60 s after the
// earliest rollout start (so jobs restarted earlier in the rollout are
// covered), or maxCounterWindow before now when that is older.
func (w Windows) CounterStart() time.Time {
	start := w.Earliest.Add(settle)
	if c := w.Now.Add(-maxCounterWindow); c.After(start) {
		return c
	}
	return start
}

// CounterDur is the length of [CounterStart, now] as a PromQL range.
func (w Windows) CounterDur() string { return promDur(w.Now.Sub(w.CounterStart())) }

// computeWindows derives the windows from the latest process start per job.
// The before window ends 60 s before the earliest start of the rollout, so no
// increase() spans a restart even when targets restart minutes apart.
// starts holds every current series' start per job (one per replica); the
// earliest replica start within rolloutSlack of the deploy bounds the before
// window, so a replica rolled first is not counted as "before".
func computeWindows(starts map[string][]float64, now time.Time) (Windows, error) {
	w := Windows{Now: now, Starts: map[string]time.Time{}}
	for job, ss := range starts {
		for _, s := range ss {
			t := unixTime(s)
			if t.After(w.Starts[job]) {
				w.Starts[job] = t
			}
			if t.After(w.Deploy) {
				w.Deploy = t
			}
		}
	}
	if len(w.Starts) == 0 {
		return Windows{}, fmt.Errorf("no process_start_time_seconds series for the target jobs")
	}
	w.Earliest = w.Deploy
	for _, job := range sortedKeys(w.Starts) {
		if w.Deploy.Sub(w.Starts[job]) > rolloutSlack {
			w.Stale = append(w.Stale, job)
			continue
		}
		w.Rollout = append(w.Rollout, job)
		for _, s := range starts[job] {
			if t := unixTime(s); w.Deploy.Sub(t) <= rolloutSlack && t.Before(w.Earliest) {
				w.Earliest = t
			}
		}
	}
	w.AfterStart = w.Deploy.Add(settle)
	w.BeforeAt = w.Earliest.Add(-settle)
	return w, nil
}

func unixTime(s float64) time.Time {
	sec, frac := math.Modf(s)
	return time.Unix(int64(sec), int64(frac*1e9))
}

func promDur(d time.Duration) string {
	s := int64(d / time.Second)
	if s < 1 {
		s = 1
	}
	return fmt.Sprintf("%ds", s)
}

// collector runs the queries; it does no evaluation.
type collector struct {
	q    Querier
	opts options
}

func (c collector) vec(ctx context.Context, key, promql string, at time.Time) (Vector, error) {
	return c.q.Query(ctx, key, promql, at)
}

// byLabel maps one label's value to the sample value (last wins).
func byLabel(v Vector, label string) map[string]float64 {
	out := map[string]float64{}
	for _, s := range v {
		out[s.Labels[label]] = s.Value
	}
	return out
}

func (c collector) byLabel(ctx context.Context, key, label, promql string, at time.Time) (map[string]float64, error) {
	v, err := c.vec(ctx, key, promql, at)
	if err != nil {
		return nil, err
	}
	return byLabel(v, label), nil
}

// scalar returns the single value of an aggregated query; ok is false when the
// query returned no series.
func (c collector) scalar(ctx context.Context, key, promql string, at time.Time) (float64, bool, error) {
	v, err := c.vec(ctx, key, promql, at)
	if err != nil || len(v) == 0 {
		return 0, false, err
	}
	return v[0].Value, true, nil
}

func (c collector) sel() string { return jobMatcher(c.opts.Jobs) }

// windows reads the start of every current target series at now.
func (c collector) windows(ctx context.Context, now time.Time) (Windows, error) {
	v, err := c.vec(ctx, "start_times", fmt.Sprintf(`process_start_time_seconds{%s}`, c.sel()), now)
	if err != nil {
		return Windows{}, err
	}
	starts := map[string][]float64{}
	for _, s := range v {
		starts[s.Labels["job"]] = append(starts[s.Labels["job"]], s.Value)
	}
	return computeWindows(starts, now)
}

// JobStarts counts the process starts of one job in the rollout window.
type JobStarts struct {
	Born, Changed, MaxPerSeries, Replicas float64
}

// Common is collected for every scraped service.
type Common struct {
	Versions map[string][]string // job -> distinct build versions
	// Starts per job since rolloutSlack before the deploy. A start is the birth
	// of a new series (new pod) or a value change of an existing one
	// (restart in place). Replicas is the number of series now; MaxPerSeries
	// the most starts of any single series.
	Starts     map[string]JobStarts
	AlertsNow  []map[string]string
	AlertsBase []map[string]string
}

func (c collector) common(ctx context.Context, w Windows) (Common, error) {
	var out Common
	bi, err := c.vec(ctx, "build_info",
		fmt.Sprintf(`max by (job, version) (orakl_build_info{binary="%s",%s})`, c.opts.binary(), c.sel()), w.Now)
	if err != nil {
		return out, err
	}
	out.Versions = map[string][]string{}
	for _, s := range bi {
		out.Versions[s.Labels["job"]] = append(out.Versions[s.Labels["job"]], s.Labels["version"])
	}
	for _, vs := range out.Versions {
		sort.Strings(vs)
	}

	ws := w.Deploy.Add(-rolloutSlack)
	rng := promDur(w.Now.Sub(ws))
	born, err := c.byLabel(ctx, "starts_born", "job",
		fmt.Sprintf(`count by (job) (min_over_time(process_start_time_seconds{%s}[%s]) >= %s)`, c.sel(), rng, promTime(ws)), w.Now)
	if err != nil {
		return out, err
	}
	changed, err := c.byLabel(ctx, "starts_changed", "job",
		fmt.Sprintf(`sum by (job) (changes(process_start_time_seconds{%s}[%s]))`, c.sel(), rng), w.Now)
	if err != nil {
		return out, err
	}
	perSeries, err := c.byLabel(ctx, "starts_max_series", "job",
		fmt.Sprintf(`max by (job) ((min_over_time(process_start_time_seconds{%[1]s}[%[2]s]) >= bool %[3]s) + changes(process_start_time_seconds{%[1]s}[%[2]s]))`, c.sel(), rng, promTime(ws)), w.Now)
	if err != nil {
		return out, err
	}
	replicas, err := c.byLabel(ctx, "replicas", "job",
		fmt.Sprintf(`count by (job) (process_start_time_seconds{%s})`, c.sel()), w.Now)
	if err != nil {
		return out, err
	}
	out.Starts = map[string]JobStarts{}
	for _, job := range c.opts.Jobs {
		out.Starts[job] = JobStarts{Born: born[job], Changed: changed[job], MaxPerSeries: perSeries[job], Replicas: replicas[job]}
	}

	const alerts = `ALERTS{alertstate="firing",alertname=~"Orakl.*"}`
	if out.AlertsNow, err = c.labelSets(ctx, "alerts_now", alerts, w.Now); err != nil {
		return out, err
	}
	if out.AlertsBase, err = c.labelSets(ctx, "alerts_before", alerts, w.BeforeAt); err != nil {
		return out, err
	}
	return out, nil
}

func (c collector) labelSets(ctx context.Context, key, promql string, at time.Time) ([]map[string]string, error) {
	v, err := c.vec(ctx, key, promql, at)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]string, 0, len(v))
	for _, s := range v {
		out = append(out, s.Labels)
	}
	return out, nil
}

// NodeData is everything the node checks evaluate.
type NodeData struct {
	Common
	UpdatesBefore    map[string]float64 // feed -> on-chain updates in the before window
	UpdatesAfter     map[string]float64 // feed -> on-chain updates in the last 5 min
	Interval         map[string]float64 // feed -> expected update interval (s)
	LocalAggAge      map[string]float64 // feed -> age of the freshest local aggregate (s)
	OnchainAgeBefore map[string]float64
	OnchainAgeNow    map[string]float64
	ReporterUp       map[string]float64 // job -> min(reporter_up)
	DelegatorErrors  map[string]float64 // job -> increase in the after window
	LeaderChanges    map[string]float64 // job -> increase in the after window
	ElectionsBefore  float64
	ElectionsAfter   float64
	SignerFailures   map[string]float64 // job -> increase in the after window
	DALMissing       float64
	DALMissingOK     bool
	CPUThrottle      map[string]float64 // pod -> throttled ratio; empty = n/a
}

func (c collector) node(ctx context.Context, w Windows) (NodeData, error) {
	var (
		d   NodeData
		err error
	)
	if d.Common, err = c.common(ctx, w); err != nil {
		return d, err
	}
	sel, after, cmp := c.sel(), w.CounterDur(), promDur(compareWindow)

	type q struct {
		dst   *map[string]float64
		key   string
		label string
		expr  string
		at    time.Time
	}
	updates := fmt.Sprintf(`sum by (name) (increase(orakl_onchain_updates_total[%s]))`, cmp)
	onchainAge := `time() - max by (name) (orakl_onchain_updated_timestamp_seconds)`
	for _, x := range []q{
		{&d.UpdatesBefore, "updates_before", "name", updates, w.BeforeAt},
		{&d.UpdatesAfter, "updates_after", "name", updates, w.Now},
		{&d.Interval, "expected_interval", "name", `max by (name) (orakl_onchain_expected_interval_seconds)`, w.Now},
		{&d.LocalAggAge, "local_aggregate_age", "name", fmt.Sprintf(`time() - max by (name) (orakl_node_local_aggregate_timestamp_seconds{%s})`, sel), w.Now},
		{&d.OnchainAgeBefore, "onchain_age_before", "name", onchainAge, w.BeforeAt},
		{&d.OnchainAgeNow, "onchain_age_now", "name", onchainAge, w.Now},
		{&d.ReporterUp, "reporter_up", "job", fmt.Sprintf(`min by (job) (orakl_node_reporter_up{%s})`, sel), w.Now},
		{&d.DelegatorErrors, "delegator_errors", "job", fmt.Sprintf(`sum by (job) (increase(orakl_node_reporter_delegator_errors_total{%s}[%s]))`, sel, after), w.Now},
		{&d.LeaderChanges, "raft_leader_changes", "job", fmt.Sprintf(`sum by (job) (increase(orakl_node_raft_leader_change_silence_seconds_count{%s}[%s]))`, sel, after), w.Now},
		{&d.SignerFailures, "signer_rotation_failures", "job", fmt.Sprintf(`sum by (job) (increase(orakl_node_signer_rotation_failures_total{%s}[%s]))`, sel, after), w.Now},
		{&d.CPUThrottle, "cpu_throttle", "pod", fmt.Sprintf(
			`sum by (pod) (rate(container_cpu_cfs_throttled_periods_total{namespace="orakl",container="orakl-node"}[%[1]s])) / sum by (pod) (rate(container_cpu_cfs_periods_total{namespace="orakl",container="orakl-node"}[%[1]s]))`, cmp), w.Now},
	} {
		if *x.dst, err = c.byLabel(ctx, x.key, x.label, x.expr, x.at); err != nil {
			return d, err
		}
	}
	elections := fmt.Sprintf(`sum(increase(orakl_node_raft_elections_started_total{%s}[%s]))`, sel, cmp)
	if d.ElectionsBefore, _, err = c.scalar(ctx, "raft_elections_before", elections, w.BeforeAt); err != nil {
		return d, err
	}
	if d.ElectionsAfter, _, err = c.scalar(ctx, "raft_elections_after", elections, w.Now); err != nil {
		return d, err
	}
	if d.DALMissing, d.DALMissingOK, err = c.scalar(ctx, "dal_missing_feeds", `max(orakl_dal_check_rest_missing_feeds)`, w.Now); err != nil {
		return d, err
	}
	return d, nil
}

// ServiceData is what the non-node service checks evaluate.
type ServiceData struct {
	Common
	Scraped bool
	// DAL
	DALMissing   float64
	DALMissingOK bool
	// delegator
	SignOK, SignNotOK, DelegatorInternalErr, NodeDelegatorErr float64
	SignOKPresent                                             bool
	// sentinel
	PollAge   float64
	PollAgeOK bool
}

func (c collector) service(ctx context.Context, w Windows) (ServiceData, error) {
	d := ServiceData{Scraped: true}
	var err error
	if d.Common, err = c.common(ctx, w); err != nil {
		return d, err
	}
	sel, after := c.sel(), w.CounterDur()
	switch c.opts.Service {
	case "dal":
		d.DALMissing, d.DALMissingOK, err = c.scalar(ctx, "dal_missing_feeds", `max(orakl_dal_check_rest_missing_feeds)`, w.Now)
	case "delegator":
		if d.SignOK, d.SignOKPresent, err = c.scalar(ctx, "delegator_sign_ok",
			fmt.Sprintf(`sum(increase(orakl_delegator_sign_requests_total{result="ok",%s}[%s]))`, sel, after), w.Now); err != nil {
			return d, err
		}
		if d.SignNotOK, _, err = c.scalar(ctx, "delegator_sign_not_ok",
			fmt.Sprintf(`sum(increase(orakl_delegator_sign_requests_total{result!="ok",%s}[%s]))`, sel, after), w.Now); err != nil {
			return d, err
		}
		if d.DelegatorInternalErr, _, err = c.scalar(ctx, "delegator_internal_errors",
			fmt.Sprintf(`(sum(increase(orakl_delegator_rpc_errors_total{%[1]s}[%[2]s])) or vector(0)) + (sum(increase(orakl_delegator_store_errors_total{%[1]s}[%[2]s])) or vector(0))`, sel, after), w.Now); err != nil {
			return d, err
		}
		d.NodeDelegatorErr, _, err = c.scalar(ctx, "node_delegator_errors",
			fmt.Sprintf(`sum(increase(orakl_node_reporter_delegator_errors_total{job=~"orakl-node.*"}[%s]))`, after), w.Now)
	case "sentinel":
		d.PollAge, d.PollAgeOK, err = c.scalar(ctx, "sentinel_poll_age",
			fmt.Sprintf(`time() - max(orakl_onchain_last_poll_success_timestamp_seconds{%s})`, sel), w.Now)
	}
	return d, err
}
