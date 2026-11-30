// Command gonogo is a read-only post-deploy go/no-go check. It reads the
// network's Prometheus through `kubectl get --raw` (instant queries only) and
// the services' public /version endpoints, compares the windows after and
// before the latest restart, and prints PASS/WARN/FAIL per check.
//
// Exit codes: 0 pass (warnings allowed), 1 fail, 2 too early or tool error.
//
//	go -C node run ./script/gonogo --net kairos [--version vX.Y.Z] [--service node] [--json] [--wait]
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"
)

const defaultPromProxy = "/api/v1/namespaces/monitoring/services/prometheus-kube-prometheus-prometheus:9090/proxy"

func main() {
	var o options
	var jobs string
	flag.StringVar(&o.Net, "net", "", "network: kairos or mainnet (required)")
	flag.StringVar(&o.Service, "service", "node", "service: node, dal, delegator, sentinel or boot-api")
	flag.StringVar(&o.Version, "version", "", "expected version, full or release prefix (v0.0.59 matches v0.0.59.<date>.<sha>)")
	flag.StringVar(&o.Context, "context", "", "kube context (default per --net)")
	flag.StringVar(&jobs, "jobs", "", "comma-separated Prometheus jobs (default per --net and --service)")
	flag.StringVar(&o.PromProxy, "prom-proxy", defaultPromProxy, "Kubernetes service-proxy path of Prometheus")
	flag.BoolVar(&o.JSON, "json", false, "print the report as JSON")
	flag.BoolVar(&o.Wait, "wait", false, "if too early, wait until the after window is usable instead of exiting 2")
	flag.StringVar(&o.Record, "record", "", "also write every Prometheus response to this directory (test fixtures)")
	flag.Parse()
	o.Jobs = splitList(jobs)
	if err := o.validate(); err != nil {
		fmt.Fprintln(os.Stderr, "gonogo:", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	runner := kubectlRunner{Context: o.Context}
	var lastNow time.Time
	d := deps{
		Querier:  kubeQuerier{Runner: runner, ProxyPath: o.PromProxy, RecordDir: o.Record},
		Versions: liveVersions{runner: runner, client: &http.Client{Timeout: 10 * time.Second}},
		Now:      func() time.Time { lastNow = time.Now(); return lastNow },
		Sleep:    sleepCtx,
	}
	code := run(ctx, o, d, os.Stdout, os.Stderr)
	if o.Record != "" {
		if err := writeMeta(o.Record, fixtureMeta{Net: o.Net, Service: o.Service, Now: lastNow.Unix()}); err != nil {
			fmt.Fprintln(os.Stderr, "gonogo: record:", err)
			code = 2
		}
	}
	os.Exit(code)
}

type deps struct {
	Querier  Querier
	Versions versionFetcher
	Now      func() time.Time
	Sleep    func(context.Context, time.Duration) error
}

// run collects, evaluates and renders; it returns the exit code.
func run(ctx context.Context, o options, d deps, stdout, stderr io.Writer) int {
	r := Report{Net: o.Net, Service: o.Service, Context: o.Context, Jobs: o.Jobs}
	r.Now = d.Now()
	c := collector{q: d.Querier, opts: o}
	scraped := len(o.Jobs) > 0

	var w Windows
	for waits := 0; scraped; waits++ {
		var err error
		w, err = c.windows(ctx, r.Now)
		if err != nil {
			return finish(stdout, o, r, nil, err)
		}
		r.Deploy, r.Window = &w.Deploy, windowLines(w)
		if !w.TooEarly() {
			break
		}
		ready := w.ReadyAt()
		r.ReadyAt = &ready
		if !o.Wait {
			r.Result, r.Exit = "TOO_EARLY", 2
			return emit(stdout, o, r)
		}
		if waits >= maxWaits {
			// Each restart moved the deploy forward again: a crash loop.
			return finish(stdout, o, r, []CheckResult{{Name: "restarts", Status: Fail,
				Summary: fmt.Sprintf("still restarting after %d waits; latest start %s", waits, fmtTime(w.Deploy))}}, nil)
		}
		fmt.Fprintf(stderr, "gonogo: too early, waiting until %s\n", fmtTime(ready))
		if err := d.Sleep(ctx, ready.Sub(r.Now)+5*time.Second); err != nil {
			return finish(stdout, o, r, nil, err)
		}
		r.Now, r.ReadyAt = d.Now(), nil
	}

	var checks []CheckResult
	switch {
	case o.Service == "node":
		nd, err := c.node(ctx, w)
		if err != nil {
			return finish(stdout, o, r, nil, err)
		}
		checks = evaluateNode(o, w, nd)
	default:
		sd := ServiceData{}
		if scraped {
			var err error
			if sd, err = c.service(ctx, w); err != nil {
				return finish(stdout, o, r, nil, err)
			}
		}
		checks = evaluateService(o, w, sd)
		// Without a /version endpoint a scraped service is fully covered by
		// the build_info version row.
		if src, ok := services[o.Service].Version[o.Net]; ok {
			got, err := d.Versions.Fetch(ctx, src)
			checks = append(checks, checkHTTPVersion(src.String(), got, err, o.Version, !scraped))
		} else if !scraped {
			checks = append(checks, checkHTTPVersion("", "", nil, o.Version, true))
		}
	}
	return finish(stdout, o, r, checks, nil)
}

func finish(out io.Writer, o options, r Report, checks []CheckResult, err error) int {
	if err != nil {
		r.Result, r.Error, r.Exit = "ERROR", err.Error(), 2
		return emit(out, o, r)
	}
	r.Checks = checks
	r.Result = string(worst(checks))
	switch {
	case r.Result == string(Fail):
		r.Exit = 1
	case allNA(checks):
		// Nothing could be checked: not a go.
		r.Result, r.Exit = string(NA), 2
	}
	return emit(out, o, r)
}

func allNA(checks []CheckResult) bool {
	for _, c := range checks {
		if c.Status != NA {
			return false
		}
	}
	return true
}

func emit(out io.Writer, o options, r Report) int {
	if o.JSON {
		if err := renderJSON(out, r); err != nil {
			return 2
		}
	} else {
		renderText(out, r)
	}
	return r.Exit
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type versionFetcher interface {
	Fetch(ctx context.Context, src versionSource) (string, error)
}

// liveVersions reads /version JSON with an HTTP GET or `kubectl get --raw`.
type liveVersions struct {
	runner kubectlRunner
	client *http.Client
}

func (l liveVersions) Fetch(ctx context.Context, src versionSource) (string, error) {
	var body []byte
	if src.KubePath != "" {
		b, err := l.runner.getRaw(ctx, src.KubePath)
		if err != nil {
			return "", err
		}
		body = b
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.URL, nil)
		if err != nil {
			return "", err
		}
		resp, err := l.client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		if body, err = io.ReadAll(io.LimitReader(resp.Body, 1<<16)); err != nil {
			return "", err
		}
	}
	return parseVersion(body)
}

func parseVersion(body []byte) (string, error) {
	var v struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return "", fmt.Errorf("decode /version: %w", err)
	}
	if strings.TrimSpace(v.Version) == "" {
		return "", fmt.Errorf("/version has no version field")
	}
	return v.Version, nil
}
