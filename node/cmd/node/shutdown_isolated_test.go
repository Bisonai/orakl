package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const isolatedEnv = "NODE_TEST_ISOLATED"

// The network watchdog giving up hands over like SIGTERM does, but exits
// non-zero so the container restarts, and always exits: also before there is
// anything to hand over, or when the hand-over hangs. A SIGTERM hand-over in
// progress is not cut short. Runs in a child process, as it exits.
func TestExitIsolated(t *testing.T) {
	if mode := os.Getenv(isolatedEnv); mode != "" {
		runIsolated(mode)
		return
	}

	for mode, want := range map[string]struct {
		steps string
		code  int
	}{
		"handover":       {"stop close wait flush", 1},
		"startup":        {"", 1},
		"hang":           {"stop", 1},
		"during sigterm": {"stop close wait flush", 0},
	} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestExitIsolated$")
			cmd.Env = append(os.Environ(), isolatedEnv+"="+mode)
			out, err := cmd.Output() // steps on stdout, logs on stderr
			var exit *exec.ExitError
			if err != nil {
				require.ErrorAs(t, err, &exit)
			}
			require.NoError(t, ctx.Err(), "did not exit")
			assert.Equal(t, want.steps, strings.Join(strings.Fields(string(out)), " "), "hand-over steps")
			assert.Equal(t, want.code, cmd.ProcessState.ExitCode())
		})
	}
}

func runIsolated(mode string) {
	isolated := make(chan struct{})
	stopping := make(chan struct{})
	steps := shutdownSteps{
		stopAggregators: func() {
			fmt.Println("stop")
			close(stopping)
			if mode == "hang" {
				select {}
			}
		},
		closeHost: func() error { fmt.Println("close"); return errors.New("no network") },
		waitAggregators: func(context.Context) error {
			time.Sleep(200 * time.Millisecond)
			fmt.Println("wait")
			return nil
		},
		flushRounds: func(context.Context) error { fmt.Println("flush"); return nil },
	}
	if mode == "startup" || mode == "hang" {
		isolatedExitTimeout = 500 * time.Millisecond
	}
	if mode != "startup" {
		go handOverOnSignal(steps, isolated)
	}
	if mode == "during sigterm" {
		time.Sleep(200 * time.Millisecond) // until the handler is registered
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		<-stopping
	}
	exitIsolated(isolated)
}
