package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Sample is one series of an instant-query result.
type Sample struct {
	Labels map[string]string
	Value  float64
}

// Vector is an instant-query result; a scalar result becomes one unlabeled sample.
type Vector []Sample

// Querier runs instant PromQL queries. key names the query stably so tests can
// serve recorded fixtures by key instead of matching PromQL text.
type Querier interface {
	Query(ctx context.Context, key, promql string, at time.Time) (Vector, error)
}

type promResponse struct {
	Status    string `json:"status"`
	ErrorType string `json:"errorType,omitempty"`
	Error     string `json:"error,omitempty"`
	Data      struct {
		ResultType string          `json:"resultType"`
		Result     json.RawMessage `json:"result"`
	} `json:"data"`
}

type promSeries struct {
	Metric map[string]string `json:"metric"`
	Value  [2]any            `json:"value"`
}

// parseResponse decodes a Prometheus /api/v1/query response body.
func parseResponse(body []byte) (Vector, error) {
	var r promResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("decode prometheus response: %w", err)
	}
	if r.Status != "success" {
		return nil, fmt.Errorf("prometheus error (%s): %s", r.ErrorType, r.Error)
	}
	switch r.Data.ResultType {
	case "vector":
		var series []promSeries
		if err := json.Unmarshal(r.Data.Result, &series); err != nil {
			return nil, fmt.Errorf("decode vector: %w", err)
		}
		out := make(Vector, 0, len(series))
		for _, s := range series {
			v, err := sampleValue(s.Value)
			if err != nil {
				return nil, err
			}
			labels := s.Metric
			if labels == nil {
				labels = map[string]string{}
			}
			out = append(out, Sample{Labels: labels, Value: v})
		}
		return out, nil
	case "scalar":
		var pair [2]any
		if err := json.Unmarshal(r.Data.Result, &pair); err != nil {
			return nil, fmt.Errorf("decode scalar: %w", err)
		}
		v, err := sampleValue(pair)
		if err != nil {
			return nil, err
		}
		return Vector{{Labels: map[string]string{}, Value: v}}, nil
	default:
		return nil, fmt.Errorf("unsupported result type %q (instant queries only)", r.Data.ResultType)
	}
}

func sampleValue(pair [2]any) (float64, error) {
	s, ok := pair[1].(string)
	if !ok {
		return 0, fmt.Errorf("unexpected sample value %v", pair[1])
	}
	return strconv.ParseFloat(s, 64)
}

// kubectlRunner runs `kubectl --context <ctx> get --raw <path>`. It is the only
// kubectl verb this tool uses, so it can never mutate the cluster.
type kubectlRunner struct {
	Context string
}

func (k kubectlRunner) getRaw(ctx context.Context, path string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "kubectl", "--context", k.Context, "get", "--raw", path)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("kubectl --context %s get --raw %s: %w: %s", k.Context, path, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

// kubeQuerier queries Prometheus through the Kubernetes API service proxy.
type kubeQuerier struct {
	Runner    kubectlRunner
	ProxyPath string // e.g. /api/v1/namespaces/monitoring/services/<svc>:9090/proxy
	RecordDir string // when set, every response is also written to <dir>/<key>.json
}

func (q kubeQuerier) Query(ctx context.Context, key, promql string, at time.Time) (Vector, error) {
	params := url.Values{}
	params.Set("query", promql)
	params.Set("time", promTime(at))
	path := strings.TrimRight(q.ProxyPath, "/") + "/api/v1/query?" + params.Encode()
	body, err := q.Runner.getRaw(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("query %s: %w", key, err)
	}
	vec, err := parseResponse(body)
	if err != nil {
		return nil, fmt.Errorf("query %s: %w", key, err)
	}
	if q.RecordDir != "" {
		if err := writeFixture(q.RecordDir, key, vec); err != nil {
			return nil, err
		}
	}
	return vec, nil
}

func promTime(t time.Time) string {
	return strconv.FormatFloat(float64(t.UnixMilli())/1000, 'f', 3, 64)
}

// recordedLabelsDropped lists labels that carry internal addresses or pod
// names; they are dropped from recorded fixtures (pod is replaced by a
// placeholder, since the CPU check keys on it) and ignored in alert identity.
var recordedLabelsDropped = map[string]bool{"instance": true, "pod": true, "endpoint": true, "host": true}

// writeFixture stores a query result in Prometheus response format, one
// series per line.
func writeFixture(dir, key string, vec Vector) error {
	type series struct {
		Metric map[string]string `json:"metric"`
		Value  [2]any            `json:"value"`
	}
	var buf bytes.Buffer
	buf.WriteString(`{"status":"success","data":{"resultType":"vector","result":[`)
	pods := map[string]string{}
	for i, s := range vec {
		m := map[string]string{}
		for k, v := range s.Labels {
			if !recordedLabelsDropped[k] {
				m[k] = v
			}
		}
		if p, ok := s.Labels["pod"]; ok {
			if pods[p] == "" {
				pods[p] = fmt.Sprintf("pod-%d", len(pods))
			}
			m["pod"] = pods[p]
		}
		b, err := json.Marshal(series{Metric: m, Value: [2]any{0, strconv.FormatFloat(s.Value, 'f', -1, 64)}})
		if err != nil {
			return err
		}
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString("\n")
		buf.Write(b)
	}
	buf.WriteString("\n]}}\n")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, key+".json"), buf.Bytes(), 0o644)
}

// fixtureMeta records the evaluation time of a recorded run so tests can
// replay it with the same clock.
type fixtureMeta struct {
	Net     string `json:"net"`
	Service string `json:"service"`
	Now     int64  `json:"now"`
}

func writeMeta(dir string, m fixtureMeta) error {
	b, err := json.MarshalIndent(m, "", " ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "meta.json"), append(b, '\n'), 0o644)
}
