package main

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

type Status string

const (
	Pass Status = "PASS"
	Warn Status = "WARN"
	Fail Status = "FAIL"
	NA   Status = "N/A"
)

// CheckResult is one row of the report.
type CheckResult struct {
	Name    string   `json:"name"`
	Status  Status   `json:"status"`
	Summary string   `json:"summary"`
	Details []string `json:"details,omitempty"`
}

func worst(rs []CheckResult) Status {
	out := Pass
	for _, r := range rs {
		switch {
		case r.Status == Fail:
			return Fail
		case r.Status == Warn:
			out = Warn
		}
	}
	return out
}

// versionMatches accepts the full build version or a release prefix of it:
// "v0.0.59" matches "v0.0.59.20261130.0040.843ed58".
func versionMatches(got, want string) bool {
	return got == want || strings.HasPrefix(got, want+".")
}

func checkVersion(jobs []string, versions map[string][]string, want string) CheckResult {
	r := CheckResult{Name: "version", Status: Pass}
	var bad, parts []string
	for _, job := range jobs {
		vs := versions[job]
		if len(vs) == 0 {
			parts = append(parts, job+"=<no orakl_build_info>")
			if want != "" {
				bad = append(bad, job+" has no orakl_build_info")
			}
			continue
		}
		parts = append(parts, job+"="+strings.Join(vs, ","))
		if want == "" {
			continue
		}
		for _, v := range vs {
			if !versionMatches(v, want) {
				bad = append(bad, fmt.Sprintf("%s runs %s, want %s", job, v, want))
			}
		}
	}
	r.Summary = strings.Join(parts, "; ")
	if want == "" {
		r.Summary += " (no --version given)"
	}
	if len(bad) > 0 {
		r.Status = Fail
		r.Details = bad
	}
	return r
}

// checkRestarts fails when a replica started more than once in the rollout
// window: a process restarted in place, or more new pods appeared than the
// job has replicas now (a replacement pod).
func checkRestarts(jobs []string, w Windows, starts map[string]JobStarts) CheckResult {
	r := CheckResult{Name: "restarts", Status: Pass}
	var parts []string
	for _, job := range jobs {
		s := starts[job]
		n := s.Born + s.Changed
		parts = append(parts, fmt.Sprintf("%s=%g", job, n))
		if s.MaxPerSeries > 1 || s.Born > s.Replicas {
			r.Status = Fail
			r.Details = append(r.Details, fmt.Sprintf("%s: %g starts for %g replica(s) since %s (crash loop or repeated rollout)", job, n, s.Replicas, fmtTime(w.Deploy.Add(-rolloutSlack))))
		}
	}
	r.Summary = "starts since deploy-10m: " + strings.Join(parts, ", ")
	for _, job := range w.Stale {
		// Its own restart is outside the before/after windows, so this run
		// does not cover it; check that rollout separately.
		if r.Status == Pass {
			r.Status = Warn
		}
		r.Details = append(r.Details, fmt.Sprintf("%s not restarted by this rollout (started %s): its deploy is not covered by the windows", job, fmtTime(w.Starts[job])))
	}
	return r
}

// quietFeeds are feeds whose local aggregate is stale on every node: the
// inputs stopped, so no on-chain update is expected. A feed without any local
// aggregate series is not quiet: its absence may itself be the regression.
func quietFeeds(feeds []string, localAge map[string]float64) map[string]bool {
	out := map[string]bool{}
	for _, f := range feeds {
		if age, ok := localAge[f]; ok && !(age < localAggFresh) {
			out[f] = true
		}
	}
	return out
}

func allFeeds(ms ...map[string]float64) []string {
	set := map[string]bool{}
	for _, m := range ms {
		for k := range m {
			set[k] = true
		}
	}
	return sortedKeys(set)
}

// classifyStopped splits feeds that updated before but not after into
// regressions (local aggregate still fresh somewhere) and quiet feeds.
// Feeds whose expected interval is not shorter than the comparison window can
// legitimately have no update in it and are skipped.
func classifyStopped(before, after, interval map[string]float64, quiet map[string]bool) (regressed, quietStopped []string) {
	for _, f := range sortedKeys(before) {
		if iv, ok := interval[f]; ok && iv >= compareWindow.Seconds() {
			continue
		}
		if before[f] > 0 && after[f] == 0 {
			if quiet[f] {
				quietStopped = append(quietStopped, f)
			} else {
				regressed = append(regressed, f)
			}
		}
	}
	return regressed, quietStopped
}

func checkFeedUpdates(d NodeData, quiet map[string]bool) CheckResult {
	r := CheckResult{Name: "updates per feed", Status: Pass}
	if len(d.UpdatesBefore) == 0 {
		return CheckResult{Name: r.Name, Status: Fail, Summary: "no orakl_onchain_updates_total data in the before window"}
	}
	regressed, quietStopped := classifyStopped(d.UpdatesBefore, d.UpdatesAfter, d.Interval, quiet)
	updating := 0
	for f := range d.UpdatesBefore {
		if d.UpdatesAfter[f] > 0 {
			updating++
		}
	}
	r.Summary = fmt.Sprintf("%d/%d feeds updated in the last 5m", updating, len(d.UpdatesBefore))
	if len(quietStopped) > 0 {
		r.Status = Warn
		r.Details = append(r.Details, "stopped but quiet (local aggregate stale on all nodes): "+list(quietStopped))
	}
	if len(regressed) > 0 {
		r.Status = Fail
		r.Details = append(r.Details, "stopped while local aggregate is fresh: "+list(regressed))
	}
	return r
}

func checkIntervalTotals(d NodeData, quiet map[string]bool) CheckResult {
	r := CheckResult{Name: "per-interval totals", Status: Pass}
	type bucket struct{ before, after float64 }
	buckets := map[string]*bucket{}
	for _, f := range allFeeds(d.UpdatesBefore, d.UpdatesAfter) {
		if quiet[f] {
			continue
		}
		if iv, ok := d.Interval[f]; ok && iv >= compareWindow.Seconds() {
			continue // too slow for a 5-min comparison, as in classifyStopped
		}
		key := "unknown"
		if iv, ok := d.Interval[f]; ok {
			key = fmt.Sprintf("%gs", iv)
		}
		if buckets[key] == nil {
			buckets[key] = &bucket{}
		}
		buckets[key].before += d.UpdatesBefore[f]
		buckets[key].after += d.UpdatesAfter[f]
	}
	var parts []string
	for _, key := range sortedKeys(buckets) {
		b := buckets[key]
		change := "n/a"
		if b.before > 0 {
			ratio := (b.after - b.before) / b.before
			change = fmt.Sprintf("%+.1f%%", ratio*100)
			if -ratio > intervalDropMax {
				r.Status = Warn
				r.Details = append(r.Details, fmt.Sprintf("%s feeds: updates dropped %.1f%% (> %.0f%%)", key, -ratio*100, intervalDropMax*100))
			}
		}
		parts = append(parts, fmt.Sprintf("%s %.0f→%.0f (%s)", key, b.before, b.after, change))
	}
	r.Summary = "updates/5m before→after, quiet excluded: " + strings.Join(parts, ", ")
	return r
}

func checkFreshOnchain(d NodeData, quiet map[string]bool) CheckResult {
	r := CheckResult{Name: "fresh on-chain", Status: Pass}
	// A feed is fresh when updated within onchainFresh or two expected
	// intervals, whichever is longer.
	fresh := func(m map[string]float64) map[string]bool {
		out := map[string]bool{}
		for f, age := range m {
			if age < math.Max(onchainFresh, 2*d.Interval[f]) {
				out[f] = true
			}
		}
		return out
	}
	before, now := fresh(d.OnchainAgeBefore), fresh(d.OnchainAgeNow)
	var lost, lostQuiet []string
	for _, f := range sortedKeys(before) {
		if !now[f] {
			if quiet[f] {
				lostQuiet = append(lostQuiet, f)
			} else {
				lost = append(lost, f)
			}
		}
	}
	r.Summary = fmt.Sprintf("updated < max(%.0fs, 2×interval) ago: %d before → %d now (of %d)", onchainFresh, len(before), len(now), len(d.OnchainAgeNow))
	if len(lostQuiet) > 0 {
		r.Status = Warn
		r.Details = append(r.Details, "no longer fresh, quiet: "+list(lostQuiet))
	}
	if len(lost) > 0 {
		r.Status = Fail
		r.Details = append(r.Details, "no longer fresh, not quiet: "+list(lost))
	}
	return r
}

func checkReporter(jobs []string, up, delegatorErrors map[string]float64) CheckResult {
	r := CheckResult{Name: "reporter", Status: Pass}
	var parts []string
	for _, job := range jobs {
		v, ok := up[job]
		switch {
		case !ok:
			r.Status = Fail
			r.Details = append(r.Details, job+": no orakl_node_reporter_up series")
			parts = append(parts, job+"=missing")
		case v == 0:
			r.Status = Fail
			r.Details = append(r.Details, job+": reporter_up = 0")
			parts = append(parts, job+"=0")
		default:
			parts = append(parts, fmt.Sprintf("%s=%g", job, v))
		}
	}
	errs := sumValues(delegatorErrors)
	r.Summary = fmt.Sprintf("min reporter_up: %s; delegator errors after deploy: %s", strings.Join(parts, ", "), num(errs))
	if errs > 0 && r.Status == Pass {
		r.Status = Warn
	}
	if errs > 0 {
		r.Details = append(r.Details, "delegator errors by job: "+kv(delegatorErrors))
	}
	return r
}

func checkRaft(leaderChanges map[string]float64, electionsBefore, electionsAfter float64) CheckResult {
	r := CheckResult{Name: "raft", Status: Pass}
	changes := sumValues(leaderChanges)
	r.Summary = fmt.Sprintf("leader changes after deploy: %s; elections/5m: %s before → %s after", num(changes), num(electionsBefore), num(electionsAfter))
	if changes > 0 {
		r.Status = Warn
		r.Details = append(r.Details, "leader changes by job: "+kv(leaderChanges))
	}
	if electionsAfter > 2*electionsBefore && electionsAfter >= minElectionsWarn {
		r.Status = Warn
		r.Details = append(r.Details, "election rate more than doubled")
	}
	return r
}

func checkSigner(failures map[string]float64) CheckResult {
	r := CheckResult{Name: "signer", Status: Pass}
	n := sumValues(failures)
	r.Summary = fmt.Sprintf("rotation failures after deploy: %s", num(n))
	if n > 0 {
		r.Status = Fail
		r.Details = append(r.Details, "by job: "+kv(failures))
	}
	return r
}

// checkDAL reports DAL feeds missing from the REST check; level is Warn for a
// node deploy and Fail for a DAL deploy.
func checkDAL(missing float64, ok bool, level Status) CheckResult {
	r := CheckResult{Name: "DAL", Status: Pass}
	if !ok {
		st := NA
		if level == Fail {
			st = Fail // a DAL deploy must keep its own check metric
		}
		return CheckResult{Name: r.Name, Status: st, Summary: "no orakl_dal_check_rest_missing_feeds series"}
	}
	r.Summary = fmt.Sprintf("missing feeds: %s", num(missing))
	if missing > 0 {
		r.Status = level
	}
	return r
}

// alertID identifies an alert series by its labels without alertstate and
// without pod/instance labels, which change when the pod is replaced.
func alertID(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		if k != "alertstate" && k != "__name__" && !recordedLabelsDropped[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + labels[k]
	}
	return strings.Join(parts, ",")
}

func alertShort(labels map[string]string) string {
	s := labels["alertname"]
	for _, k := range []string{"job", "name", "severity"} {
		if v := labels[k]; v != "" {
			s += " " + k + "=" + v
		}
	}
	return s
}

// checkAlerts fails on Orakl* alerts firing now that were not firing before
// the deploy. ownJobs, when set, limits FAIL to alerts of those jobs; newly
// firing alerts of other jobs then only warn (used for non-node services, whose
// alerts are not the node's feed alerts).
func checkAlerts(now, base []map[string]string, ownJobs []string) CheckResult {
	r := CheckResult{Name: "alerts", Status: Pass}
	was := map[string]bool{}
	for _, l := range base {
		was[alertID(l)] = true
	}
	own := map[string]bool{}
	for _, j := range ownJobs {
		own[j] = true
	}
	var fresh, other, old []string
	for _, l := range now {
		switch {
		case was[alertID(l)]:
			old = append(old, alertShort(l))
		case len(own) > 0 && !own[l["job"]]:
			other = append(other, alertShort(l))
		default:
			fresh = append(fresh, alertShort(l))
		}
	}
	sort.Strings(fresh)
	sort.Strings(other)
	sort.Strings(old)
	r.Summary = fmt.Sprintf("Orakl* firing now: %d (new since before deploy: %d)", len(now), len(fresh)+len(other))
	if len(old) > 0 {
		r.Details = append(r.Details, "already firing before deploy: "+list(old))
	}
	if len(other) > 0 {
		r.Status = Warn
		r.Details = append(r.Details, "newly firing, other jobs: "+list(other))
	}
	if len(fresh) > 0 {
		r.Status = Fail
		r.Details = append(r.Details, "newly firing: "+list(fresh))
	}
	return r
}

func checkCPU(throttle map[string]float64) CheckResult {
	r := CheckResult{Name: "CPU", Status: Pass}
	if len(throttle) == 0 {
		return CheckResult{Name: r.Name, Status: NA, Summary: "container_cpu_cfs_throttled_periods_total not available for orakl-node"}
	}
	var parts []string
	for _, pod := range sortedKeys(throttle) {
		v := throttle[pod]
		if math.IsNaN(v) {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%.1f%%", pod, v*100))
		if v > cpuThrottleMax {
			r.Status = Warn
			r.Details = append(r.Details, fmt.Sprintf("%s throttled %.1f%% of periods (> %.0f%%)", pod, v*100, cpuThrottleMax*100))
		}
	}
	if len(parts) == 0 {
		return CheckResult{Name: r.Name, Status: NA, Summary: "no CPU periods recorded for orakl-node (no CPU limit?)"}
	}
	r.Summary = "throttled periods (5m): " + strings.Join(parts, ", ")
	return r
}

// evaluateNode turns collected node data into report rows.
func evaluateNode(o options, w Windows, d NodeData) []CheckResult {
	quiet := quietFeeds(allFeeds(d.UpdatesBefore, d.UpdatesAfter, d.OnchainAgeBefore, d.OnchainAgeNow), d.LocalAggAge)
	return []CheckResult{
		checkVersion(o.Jobs, d.Versions, o.Version),
		checkRestarts(o.Jobs, w, d.Starts),
		checkFeedUpdates(d, quiet),
		checkIntervalTotals(d, quiet),
		checkFreshOnchain(d, quiet),
		checkReporter(o.Jobs, d.ReporterUp, d.DelegatorErrors),
		checkRaft(d.LeaderChanges, d.ElectionsBefore, d.ElectionsAfter),
		checkSigner(d.SignerFailures),
		checkDAL(d.DALMissing, d.DALMissingOK, Warn),
		checkAlerts(d.AlertsNow, d.AlertsBase, nil),
		checkCPU(d.CPUThrottle),
	}
}

// checkHTTPVersion compares the version served by the service's /version
// endpoint; src is empty when no endpoint is reachable from here.
// only is true when /version is the service's only version source; then an
// unreachable endpoint with --version given fails instead of warning.
func checkHTTPVersion(src string, got string, err error, want string, only bool) CheckResult {
	r := CheckResult{Name: "http version", Status: Pass}
	switch {
	case src == "":
		r.Status = NA
		r.Summary = "no /version endpoint reachable from here"
		if want != "" {
			r.Status = Warn
			r.Summary += "; --version not verified"
		}
	case err != nil:
		// Unreachable from this machine is not by itself a deploy failure,
		// unless it is the only way to verify --version.
		r.Status = Warn
		if only && want != "" {
			r.Status = Fail
		}
		r.Summary = src + ": " + err.Error() + " (not verified)"
	default:
		r.Summary = src + " → " + got
		if want != "" && !versionMatches(got, want) {
			r.Status = Fail
			r.Details = []string{fmt.Sprintf("serves %s, want %s", got, want)}
		}
	}
	return r
}

func checkDelegator(d ServiceData) CheckResult {
	r := CheckResult{Name: "delegator", Status: Pass}
	r.Summary = fmt.Sprintf("sign ok: %s, sign not ok: %s, rpc+store errors: %s, node-side delegator errors: %s (after deploy)",
		num(d.SignOK), num(d.SignNotOK), num(d.DelegatorInternalErr), num(d.NodeDelegatorErr))
	if d.SignNotOK > 0 || d.DelegatorInternalErr > 0 {
		r.Status = Warn
	}
	if !d.SignOKPresent || d.SignOK == 0 {
		r.Status = Fail
		r.Details = append(r.Details, "no successful sign requests after deploy")
	}
	if d.NodeDelegatorErr > 0 {
		r.Status = Fail
		r.Details = append(r.Details, "nodes report delegator errors after deploy")
	}
	return r
}

func checkSentinelPoll(age float64, ok bool) CheckResult {
	r := CheckResult{Name: "sentinel poll", Status: Pass}
	if !ok {
		return CheckResult{Name: r.Name, Status: Fail, Summary: "no orakl_onchain_last_poll_success_timestamp_seconds series"}
	}
	r.Summary = fmt.Sprintf("last successful on-chain poll %.0fs ago", age)
	if !(age < sentinelPollAge) {
		r.Status = Fail
	}
	return r
}

// evaluateService turns collected service data into report rows.
func evaluateService(o options, w Windows, d ServiceData) []CheckResult {
	var out []CheckResult
	if !d.Scraped {
		out = append(out, CheckResult{Name: "prometheus", Status: NA,
			Summary: fmt.Sprintf("%s is not scraped on %s: version/restarts/signal not checked", o.Service, o.Net)})
		return out
	}
	out = append(out, checkVersion(o.Jobs, d.Versions, o.Version), checkRestarts(o.Jobs, w, d.Starts))
	switch o.Service {
	case "dal":
		out = append(out, checkDAL(d.DALMissing, d.DALMissingOK, Fail))
	case "delegator":
		out = append(out, checkDelegator(d))
	case "sentinel":
		out = append(out, checkSentinelPoll(d.PollAge, d.PollAgeOK))
	}
	return append(out, checkAlerts(d.AlertsNow, d.AlertsBase, o.Jobs))
}

// list joins names, truncating long lists for the table.
func list(xs []string) string {
	const max = 15
	if len(xs) <= max {
		return strings.Join(xs, ", ")
	}
	return fmt.Sprintf("%s, … (+%d more)", strings.Join(xs[:max], ", "), len(xs)-max)
}

func kv(m map[string]float64) string {
	var parts []string
	for _, k := range sortedKeys(m) {
		parts = append(parts, k+"="+num(m[k]))
	}
	return strings.Join(parts, ", ")
}

func num(v float64) string { return fmt.Sprintf("%.4g", v) }

func sumValues(m map[string]float64) float64 {
	var s float64
	for _, v := range m {
		s += v
	}
	return s
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
