package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
)

// Report is the full result; it is also the --json output.
type Report struct {
	Net     string        `json:"net"`
	Service string        `json:"service"`
	Context string        `json:"context"`
	Jobs    []string      `json:"jobs"`
	Now     time.Time     `json:"now"`
	Deploy  *time.Time    `json:"deploy,omitempty"`
	ReadyAt *time.Time    `json:"ready_at,omitempty"`
	Window  []string      `json:"windows,omitempty"`
	Checks  []CheckResult `json:"checks"`
	Result  string        `json:"result"` // PASS, WARN, FAIL, TOO_EARLY, ERROR
	Error   string        `json:"error,omitempty"`
	Exit    int           `json:"exit_code"`
}

func fmtTime(t time.Time) string { return t.Format("2006-01-02 15:04:05 MST") }

func windowLines(w Windows) []string {
	var starts []string
	for _, job := range sortedKeys(w.Starts) {
		starts = append(starts, job+" "+w.Starts[job].Format("15:04:05"))
	}
	after := fmt.Sprintf("after   %s → now (%s); feed comparisons use the last %s, counters the last %s", fmtTime(w.AfterStart), w.Now.Sub(w.AfterStart).Round(time.Second), compareWindow, w.Now.Sub(w.CounterStart()).Round(time.Second))
	if w.TooEarly() {
		after = fmt.Sprintf("after   starts %s, usable from %s", fmtTime(w.AfterStart), fmtTime(w.ReadyAt()))
	}
	return []string{
		fmt.Sprintf("deploy  %s (latest start: %s)", fmtTime(w.Deploy), strings.Join(starts, ", ")),
		after,
		fmt.Sprintf("before  %s ending %s (earliest rollout start - %s)", compareWindow, fmtTime(w.BeforeAt), settle),
	}
}

func renderText(out io.Writer, r Report) {
	fmt.Fprintf(out, "gonogo  net=%s service=%s context=%s jobs=%s\n", r.Net, r.Service, r.Context, strings.Join(r.Jobs, ","))
	fmt.Fprintf(out, "now     %s\n", fmtTime(r.Now))
	for _, l := range r.Window {
		fmt.Fprintln(out, l)
	}
	switch r.Result {
	case "TOO_EARLY":
		fmt.Fprintf(out, "\nTOO EARLY: the after window needs %s after the deploy; ready at %s (in %s). Rerun then or pass --wait.\n",
			minAfter, fmtTime(*r.ReadyAt), r.ReadyAt.Sub(r.Now).Round(time.Second))
		return
	case "ERROR":
		fmt.Fprintf(out, "\nERROR: %s\n", r.Error)
		return
	}
	fmt.Fprintln(out)
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CHECK\tSTATUS\tSUMMARY")
	for _, c := range r.Checks {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", c.Name, c.Status, c.Summary)
		for _, d := range c.Details {
			fmt.Fprintf(tw, "\t\t  - %s\n", d)
		}
	}
	tw.Flush()
	warns := 0
	for _, c := range r.Checks {
		if c.Status == Warn {
			warns++
		}
	}
	fmt.Fprintf(out, "\nRESULT: %s (%d warning(s); exit %d)\n", r.Result, warns, r.Exit)
}

func renderJSON(out io.Writer, r Report) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}
