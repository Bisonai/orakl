package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fixtureQuerier replays responses recorded with --record, keyed by query key.
// mutate, when set, edits a response before it is returned.
type fixtureQuerier struct {
	t      *testing.T
	dir    string
	mutate func(key string, v Vector) Vector
}

func (f fixtureQuerier) Query(_ context.Context, key, _ string, _ time.Time) (Vector, error) {
	f.t.Helper()
	body, err := os.ReadFile(filepath.Join(f.dir, key+".json"))
	if err != nil {
		f.t.Fatalf("missing fixture %s: %v", key, err)
	}
	v, err := parseResponse(body)
	if err != nil {
		f.t.Fatalf("fixture %s: %v", key, err)
	}
	if f.mutate != nil {
		v = f.mutate(key, v)
	}
	return v, nil
}

type stubVersions struct {
	version string
	err     error
}

func (s stubVersions) Fetch(context.Context, versionSource) (string, error) { return s.version, s.err }

func loadMeta(t *testing.T, dir string) fixtureMeta {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m fixtureMeta
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// replay runs the tool against a recorded fixture directory and returns the
// exit code and the decoded JSON report.
func replay(t *testing.T, fixture string, edit func(*options), mutate func(string, Vector) Vector) (int, Report) {
	t.Helper()
	dir := filepath.Join("testdata", fixture)
	meta := loadMeta(t, dir)
	o := options{Net: meta.Net, Service: meta.Service, JSON: true}
	if edit != nil {
		edit(&o)
	}
	if err := o.validate(); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(meta.Now, 0)
	d := deps{
		Querier:  fixtureQuerier{t: t, dir: dir, mutate: mutate},
		Versions: stubVersions{version: "v0.0.6.20261123.0616.9ea11e8"},
		Now:      func() time.Time { return now },
		Sleep: func(_ context.Context, dur time.Duration) error {
			now = now.Add(dur)
			return nil
		},
	}
	var out bytes.Buffer
	code := run(context.Background(), o, d, &out, &bytes.Buffer{})
	var r Report
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		t.Fatalf("decode report: %v\n%s", err, out.String())
	}
	return code, r
}

func check(t *testing.T, r Report, name string) CheckResult {
	t.Helper()
	for _, c := range r.Checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no check %q in %+v", name, r.Checks)
	return CheckResult{}
}

func setValue(v Vector, label, value string, x float64) Vector {
	for i := range v {
		if v[i].Labels[label] == value {
			v[i].Value = x
			return v
		}
	}
	return append(v, Sample{Labels: map[string]string{label: value}, Value: x})
}

func TestReplayLive(t *testing.T) {
	for _, fixture := range []string{"kairos_node", "mainnet_node", "mainnet_delegator"} {
		t.Run(fixture, func(t *testing.T) {
			code, r := replay(t, fixture, nil, nil)
			if code != 0 || r.Result == "FAIL" || r.Result == "ERROR" {
				t.Fatalf("recorded healthy deploy: exit %d result %s: %+v", code, r.Result, r.Checks)
			}
			for _, c := range r.Checks {
				if c.Status == Fail {
					t.Errorf("unexpected FAIL: %+v", c)
				}
			}
		})
	}
}

func TestVersion(t *testing.T) {
	code, r := replay(t, "kairos_node", func(o *options) { o.Version = "v0.0.59" }, nil)
	if c := check(t, r, "version"); c.Status != Pass || code != 0 {
		t.Fatalf("release prefix should match: exit %d %+v", code, c)
	}
	code, r = replay(t, "kairos_node", func(o *options) { o.Version = "v0.0.58" }, nil)
	if c := check(t, r, "version"); c.Status != Fail || code != 1 || len(c.Details) != 2 {
		t.Fatalf("mismatch must fail on both jobs: exit %d %+v", code, c)
	}
	// v0.0.5 is a prefix of v0.0.59 as a string but not a release prefix.
	if _, r = replay(t, "kairos_node", func(o *options) { o.Version = "v0.0.5" }, nil); check(t, r, "version").Status != Fail {
		t.Fatal("v0.0.5 must not match v0.0.59.*")
	}
}

func TestTooEarly(t *testing.T) {
	meta := loadMeta(t, filepath.Join("testdata", "kairos_node"))
	// Pretend orakl-node-2 started two minutes before the recorded now.
	recent := func(key string, v Vector) Vector {
		if key == "start_times" {
			v = setValue(v, "job", "orakl-node-2", float64(meta.Now-120))
		}
		return v
	}
	code, r := replay(t, "kairos_node", nil, recent)
	if code != 2 || r.Result != "TOO_EARLY" || r.ReadyAt == nil {
		t.Fatalf("want TOO_EARLY exit 2, got exit %d %s", code, r.Result)
	}
	if want := time.Unix(meta.Now-120, 0).Add(minAfter); !r.ReadyAt.Equal(want) {
		t.Fatalf("ready at %s, want %s", r.ReadyAt, want)
	}
	// --wait sleeps until ready and then evaluates.
	code, r = replay(t, "kairos_node", func(o *options) { o.Wait = true }, recent)
	if r.Result == "TOO_EARLY" || code == 2 {
		t.Fatalf("--wait should evaluate after sleeping, got exit %d %s", code, r.Result)
	}
	if r.Now.Before(time.Unix(meta.Now-120, 0).Add(minAfter)) {
		t.Fatalf("evaluated at %s, before the window was ready", r.Now)
	}
}

func TestRestartInWindow(t *testing.T) {
	code, r := replay(t, "mainnet_node", nil, func(key string, v Vector) Vector {
		switch key {
		case "starts_changed", "starts_max_series":
			// One more start of the same series after the rollout one.
			v = setValue(v, "job", "orakl-node-kf", byLabel(v, "job")["orakl-node-kf"]+1)
		}
		return v
	})
	c := check(t, r, "restarts")
	if c.Status != Fail || code != 1 || !strings.Contains(strings.Join(c.Details, " "), "orakl-node-kf: 2 starts for 1 replica(s)") {
		t.Fatalf("second start must fail: exit %d %+v", code, c)
	}
}

func TestQuietVersusRegression(t *testing.T) {
	const regressed, quiet = "BTC-USDT", "AAPL-USD"
	stop := func(stale bool) func(string, Vector) Vector {
		return func(key string, v Vector) Vector {
			switch key {
			case "updates_after":
				v = setValue(v, "name", regressed, 0)
				v = setValue(v, "name", quiet, 0)
			case "local_aggregate_age":
				v = setValue(v, "name", quiet, 900) // inputs stopped on every node
				if stale {
					v = setValue(v, "name", regressed, 900)
				}
			}
			return v
		}
	}

	code, r := replay(t, "kairos_node", nil, stop(false))
	c := check(t, r, "updates per feed")
	details := strings.Join(c.Details, "\n")
	if c.Status != Fail || code != 1 {
		t.Fatalf("fresh local aggregate + no updates must fail: exit %d %+v", code, c)
	}
	if !strings.Contains(details, "aggregate is fresh: "+regressed) || !strings.Contains(details, "quiet (local aggregate stale on all nodes): "+quiet) {
		t.Fatalf("wrong classification: %s", details)
	}

	code, r = replay(t, "kairos_node", nil, stop(true))
	if c := check(t, r, "updates per feed"); c.Status != Warn || code != 0 {
		t.Fatalf("all stopped feeds quiet must only warn: exit %d %+v", code, c)
	}
}

func TestFreshOnchainIgnoresQuiet(t *testing.T) {
	const feed = "AAPL-USD"
	mutate := func(fresh bool) func(string, Vector) Vector {
		return func(key string, v Vector) Vector {
			switch key {
			case "onchain_age_now":
				v = setValue(v, "name", feed, 600)
			case "local_aggregate_age":
				if !fresh {
					v = setValue(v, "name", feed, 600)
				}
			}
			return v
		}
	}
	if _, r := replay(t, "kairos_node", nil, mutate(true)); check(t, r, "fresh on-chain").Status != Fail {
		t.Fatal("stale on-chain with fresh local aggregate must fail")
	}
	if _, r := replay(t, "kairos_node", nil, mutate(false)); check(t, r, "fresh on-chain").Status != Warn {
		t.Fatal("stale on-chain for a quiet feed must warn")
	}
}

func TestAlertNewlyFiring(t *testing.T) {
	code, r := replay(t, "kairos_node", nil, func(key string, v Vector) Vector {
		if key == "alerts_now" {
			v = append(v, Sample{Labels: map[string]string{
				"__name__": "ALERTS", "alertname": "OraklNodeFeedStale", "alertstate": "firing", "job": "orakl-node", "severity": "critical",
			}, Value: 1})
		}
		return v
	})
	c := check(t, r, "alerts")
	if c.Status != Fail || code != 1 || !strings.Contains(strings.Join(c.Details, " "), "newly firing: OraklNodeFeedStale") {
		t.Fatalf("new alert must fail: exit %d %+v", code, c)
	}
	// The alert recorded as firing before the deploy is not new.
	if !strings.Contains(strings.Join(c.Details, " "), "already firing before deploy: OraklBalanceLow") {
		t.Fatalf("pre-existing alert not reported as such: %+v", c)
	}
}

func TestReporterDown(t *testing.T) {
	code, r := replay(t, "mainnet_node", nil, func(key string, v Vector) Vector {
		if key == "reporter_up" {
			v = setValue(v, "job", "orakl-node", 0)
		}
		return v
	})
	if c := check(t, r, "reporter"); c.Status != Fail || code != 1 {
		t.Fatalf("reporter_up 0 must fail: exit %d %+v", code, c)
	}
}

func TestDelegatorService(t *testing.T) {
	code, r := replay(t, "mainnet_delegator", func(o *options) { o.Version = "v0.0.7" }, nil)
	if code != 1 || check(t, r, "version").Status != Fail || check(t, r, "http version").Status != Fail {
		t.Fatalf("version mismatch must fail on build_info and /version: exit %d %+v", code, r.Checks)
	}
	code, r = replay(t, "mainnet_delegator", nil, func(key string, v Vector) Vector {
		if key == "delegator_sign_ok" {
			return Vector{{Labels: map[string]string{}, Value: 0}}
		}
		return v
	})
	if c := check(t, r, "delegator"); c.Status != Fail || code != 1 {
		t.Fatalf("no successful signs must fail: exit %d %+v", code, c)
	}
}

func TestUnscrapedService(t *testing.T) {
	for _, tc := range []struct {
		net, version string
		want         Status
	}{
		{"mainnet", "", NA},
		{"mainnet", "v0.0.29", Warn},
		{"kairos", "v0.0.30", Fail},
	} {
		o := options{Net: tc.net, Service: "boot-api", Version: tc.version, JSON: true}
		if err := o.validate(); err != nil {
			t.Fatal(err)
		}
		d := deps{
			Querier:  fixtureQuerier{t: t, dir: "does-not-exist"}, // must not be queried
			Versions: stubVersions{version: "v0.0.29.20261125.0547.8d93804"},
			Now:      time.Now,
		}
		var out bytes.Buffer
		run(context.Background(), o, d, &out, &bytes.Buffer{})
		var r Report
		if err := json.Unmarshal(out.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		if c := check(t, r, "http version"); c.Status != tc.want {
			t.Errorf("%s %s: http version %s, want %s (%s)", tc.net, tc.version, c.Status, tc.want, c.Summary)
		}
	}
}

func TestHTTPVersionError(t *testing.T) {
	if c := checkHTTPVersion("https://x/version", "", errors.New("HTTP 502"), "", false); c.Status != Warn {
		t.Fatalf("unreachable /version must warn: %+v", c)
	}
	if c := checkHTTPVersion("https://x/version", "", errors.New("HTTP 503"), "v1", true); c.Status != Fail {
		t.Fatalf("unreachable only version source with --version must fail: %+v", c)
	}
}

func TestComputeWindows(t *testing.T) {
	base := float64(1_800_000_000)
	w, err := computeWindows(map[string][]float64{
		"a":   {base + 30, base}, // two replicas: earliest bounds the before window
		"b":   {base + 90},       // same rollout, 90 s later
		"old": {base - 86400*3},  // not restarted
	}, time.Unix(int64(base)+3600, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !w.Deploy.Equal(unixTime(base + 90)) {
		t.Errorf("deploy = %s", w.Deploy)
	}
	if !w.BeforeAt.Equal(unixTime(base - 60)) {
		t.Errorf("before window must end 60 s before the earliest rollout start, got %s", w.BeforeAt)
	}
	if !w.AfterStart.Equal(unixTime(base + 150)) {
		t.Errorf("after start = %s", w.AfterStart)
	}
	if strings.Join(w.Rollout, ",") != "a,b" || strings.Join(w.Stale, ",") != "old" {
		t.Errorf("rollout %v stale %v", w.Rollout, w.Stale)
	}
	if w.TooEarly() {
		t.Error("an hour after the deploy is not too early")
	}
	if _, err := computeWindows(nil, time.Now()); err == nil {
		t.Error("no starts must be an error")
	}
}

func TestIntervalTotals(t *testing.T) {
	d := NodeData{
		UpdatesBefore: map[string]float64{"a": 20, "b": 20, "c": 5, "q": 5},
		UpdatesAfter:  map[string]float64{"a": 20, "b": 10, "c": 5, "q": 0},
		Interval:      map[string]float64{"a": 15, "b": 15, "c": 60, "q": 60},
	}
	c := checkIntervalTotals(d, map[string]bool{"q": true})
	if c.Status != Warn || len(c.Details) != 1 || !strings.HasPrefix(c.Details[0], "15s feeds") {
		t.Fatalf("15s bucket dropped 25%%, quiet 60s feed excluded: %+v", c)
	}
}

func TestCPUNotAvailable(t *testing.T) {
	if c := checkCPU(nil); c.Status != NA {
		t.Fatalf("missing cadvisor metric must be n/a: %+v", c)
	}
	if c := checkCPU(map[string]float64{"p": 0.25}); c.Status != Warn {
		t.Fatalf("25%% throttling must warn: %+v", c)
	}
}

func TestParseResponse(t *testing.T) {
	v, err := parseResponse([]byte(`{"status":"success","data":{"resultType":"scalar","result":[1.5,"42"]}}`))
	if err != nil || len(v) != 1 || v[0].Value != 42 {
		t.Fatalf("scalar: %v %v", v, err)
	}
	if _, err := parseResponse([]byte(`{"status":"error","errorType":"bad_data","error":"parse error"}`)); err == nil {
		t.Fatal("error status must be an error")
	}
	if _, err := parseResponse([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`)); err == nil {
		t.Fatal("range results must be rejected")
	}
}

func TestJobMatcher(t *testing.T) {
	if got := jobMatcher([]string{"orakl-node", "orakl/orakl-sentinel"}); got != `job=~"orakl-node|orakl/orakl-sentinel"` {
		t.Fatal(got)
	}
	if got := jobMatcher([]string{"a.b"}); got != `job=~"a\\.b"` {
		t.Fatal(got)
	}
}

func TestStaleJobWarns(t *testing.T) {
	_, r := replay(t, "mainnet_node", nil, func(key string, v Vector) Vector {
		if key == "start_times" {
			// orakl-node-kf rolled out 20 min before orakl-node: separate rollout.
			v = setValue(v, "job", "orakl-node-kf", byLabel(v, "job")["orakl-node"]-1200)
		}
		return v
	})
	c := check(t, r, "restarts")
	if c.Status != Warn || !strings.Contains(strings.Join(c.Details, " "), "orakl-node-kf not restarted by this rollout") {
		t.Fatalf("job outside the rollout must warn: %+v", c)
	}
}

func TestAlertIdentityIgnoresPod(t *testing.T) {
	base := []map[string]string{{"alertname": "OraklX", "job": "orakl-node", "pod": "orakl-node-abc", "instance": "10.0.0.1:3030"}}
	now := []map[string]string{{"alertname": "OraklX", "job": "orakl-node", "pod": "orakl-node-xyz", "instance": "10.0.0.2:3030"}}
	if c := checkAlerts(now, base, nil); c.Status != Pass {
		t.Fatalf("same alert on the replacement pod is not new: %+v", c)
	}
}

func TestAlertsOtherJobsWarnForServices(t *testing.T) {
	now := []map[string]string{{"alertname": "OraklBalanceLow", "job": "orakl-balance"}}
	if c := checkAlerts(now, nil, []string{"orakl-delegator"}); c.Status != Warn {
		t.Fatalf("other job's new alert must only warn for a service: %+v", c)
	}
	if c := checkAlerts(now, nil, nil); c.Status != Fail {
		t.Fatalf("node deploy fails on any new Orakl alert: %+v", c)
	}
}

func TestMissingLocalAggregateIsNotQuiet(t *testing.T) {
	const feed = "BTC-USDT"
	_, r := replay(t, "kairos_node", nil, func(key string, v Vector) Vector {
		switch key {
		case "updates_after":
			v = setValue(v, "name", feed, 0)
		case "local_aggregate_age":
			out := v[:0]
			for _, s := range v {
				if s.Labels["name"] != feed {
					out = append(out, s)
				}
			}
			v = out
		}
		return v
	})
	if c := check(t, r, "updates per feed"); c.Status != Fail {
		t.Fatalf("a feed that lost its local aggregate series must fail: %+v", c)
	}
}

func TestLongIntervalFeedNotStopped(t *testing.T) {
	d := NodeData{
		UpdatesBefore:    map[string]float64{"slow": 1},
		UpdatesAfter:     map[string]float64{"slow": 0},
		Interval:         map[string]float64{"slow": 600},
		OnchainAgeNow:    map[string]float64{"slow": 400},
		OnchainAgeBefore: map[string]float64{"slow": 30},
		LocalAggAge:      map[string]float64{"slow": 5},
	}
	quiet := quietFeeds([]string{"slow"}, d.LocalAggAge)
	if c := checkFeedUpdates(d, quiet); c.Status != Pass {
		t.Fatalf("600 s feed without update in 5 min is fine: %+v", c)
	}
	if c := checkFreshOnchain(d, quiet); c.Status != Pass {
		t.Fatalf("600 s feed updated 400 s ago is fresh: %+v", c)
	}
}

func TestCounterWindowCapped(t *testing.T) {
	w, err := computeWindows(map[string][]float64{"a": {1_800_000_000}}, time.Unix(1_800_000_000+86400, 0))
	if err != nil {
		t.Fatal(err)
	}
	if got := w.CounterDur(); got != "3600s" {
		t.Fatalf("counter window = %s, want capped to 3600s", got)
	}
	w.Now = w.Deploy.Add(10 * time.Minute)
	if got := w.CounterDur(); got != "540s" {
		t.Fatalf("counter window = %s, want deploy+60s..now", got)
	}
}

func TestCPUAllNaN(t *testing.T) {
	if c := checkCPU(map[string]float64{"p": math.NaN()}); c.Status != NA {
		t.Fatalf("all-NaN throttling must be n/a: %+v", c)
	}
}

func TestRestartsReplicas(t *testing.T) {
	w := Windows{Deploy: time.Unix(1_800_000_000, 0)}
	rollout := map[string]JobStarts{"dal": {Born: 2, MaxPerSeries: 1, Replicas: 2}}
	if c := checkRestarts([]string{"dal"}, w, rollout); c.Status != Pass {
		t.Fatalf("one rollout of 2 replicas is not a restart: %+v", c)
	}
	replaced := map[string]JobStarts{"dal": {Born: 3, MaxPerSeries: 1, Replicas: 2}}
	if c := checkRestarts([]string{"dal"}, w, replaced); c.Status != Fail {
		t.Fatalf("a replacement pod must fail: %+v", c)
	}
}

func TestDALMissingSeries(t *testing.T) {
	if c := checkDAL(0, false, Fail); c.Status != Fail {
		t.Fatalf("DAL deploy without its check metric must fail: %+v", c)
	}
	if c := checkDAL(0, false, Warn); c.Status != NA {
		t.Fatalf("node deploy: n/a: %+v", c)
	}
}

func TestRaftSingleElection(t *testing.T) {
	if c := checkRaft(nil, 0, 1); c.Status != Pass {
		t.Fatalf("one election after none is not a doubled rate: %+v", c)
	}
	if c := checkRaft(nil, 2, 10); c.Status != Warn {
		t.Fatalf("2 -> 10 must warn: %+v", c)
	}
}

func TestWaitCrashLoopFails(t *testing.T) {
	dir := filepath.Join("testdata", "kairos_node")
	meta := loadMeta(t, dir)
	o := options{Net: "kairos", Service: "node", JSON: true, Wait: true}
	if err := o.validate(); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(meta.Now, 0)
	d := deps{
		// Every start query sees a start one minute ago: it keeps restarting.
		Querier: fixtureQuerier{t: t, dir: dir, mutate: func(key string, v Vector) Vector {
			if key == "start_times" {
				v = setValue(v, "job", "orakl-node", float64(now.Unix()-60))
			}
			return v
		}},
		Now:   func() time.Time { return now },
		Sleep: func(_ context.Context, dur time.Duration) error { now = now.Add(dur); return nil },
	}
	var out bytes.Buffer
	if code := run(context.Background(), o, d, &out, &bytes.Buffer{}); code != 1 {
		t.Fatalf("crash loop under --wait must fail, got exit %d: %s", code, out.String())
	}
}

func TestAllNAExit2(t *testing.T) {
	o := options{Net: "mainnet", Service: "boot-api", JSON: true}
	if err := o.validate(); err != nil {
		t.Fatal(err)
	}
	d := deps{Querier: fixtureQuerier{t: t, dir: "does-not-exist"}, Versions: stubVersions{}, Now: time.Now}
	if code := run(context.Background(), o, d, &bytes.Buffer{}, &bytes.Buffer{}); code != 2 {
		t.Fatalf("nothing checked must exit 2, got %d", code)
	}
}

func TestIntervalTotalsSkipSlowFeeds(t *testing.T) {
	d := NodeData{
		UpdatesBefore: map[string]float64{"slow": 1},
		UpdatesAfter:  map[string]float64{"slow": 0},
		Interval:      map[string]float64{"slow": 600},
	}
	if c := checkIntervalTotals(d, nil); c.Status != Pass {
		t.Fatalf("600 s feeds are not compared over 5 min: %+v", c)
	}
}
