package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"bisonai.com/orakl/node/pkg/admin"
	adminMetrics "bisonai.com/orakl/node/pkg/admin/metrics"
	adminUtils "bisonai.com/orakl/node/pkg/admin/utils"
	"bisonai.com/orakl/node/pkg/aggregator"
	"bisonai.com/orakl/node/pkg/bus"
	"bisonai.com/orakl/node/pkg/checker/ping"
	"bisonai.com/orakl/node/pkg/fetcher"
	"bisonai.com/orakl/node/pkg/libp2p/helper"
	libp2pSetup "bisonai.com/orakl/node/pkg/libp2p/setup"
	"bisonai.com/orakl/node/pkg/nodestate"
	"bisonai.com/orakl/node/pkg/reporter"
	"bisonai.com/orakl/node/pkg/utils/buildinfo"
	"bisonai.com/orakl/node/pkg/utils/loginit"
	"bisonai.com/orakl/node/pkg/utils/retrier"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/rs/zerolog/log"
)

func main() {
	ctx := context.Background()

	if len(os.Args) > 1 && os.Args[1] == "state" {
		if err := runState(ctx, os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "admin" {
		if err := runAdmin(ctx, os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(adminExitCode(err))
		}
		return
	}

	loginit.InitZeroLog()
	buildinfo.Register("node")

	// fail before joining the network if ADMIN_AUTH_REQUIRED can't be met;
	// admin.Run checks again for the other binaries
	if _, err := adminUtils.AdminToken(); err != nil {
		log.Error().Err(err).Msg("Failed to resolve admin token")
		os.Exit(1)
	}

	// optional metrics-only listener (GET /metrics), separate from the admin API
	if port := os.Getenv("METRICS_PORT"); port != "" {
		mp, _ := strconv.Atoi(port)
		ap, _ := strconv.Atoi(adminPort())
		if mp != 0 && mp == ap {
			log.Error().Str("port", port).Msg("METRICS_PORT must differ from APP_PORT")
			os.Exit(1)
		}
		if _, err := adminMetrics.StartServer(port); err != nil {
			log.Error().Err(err).Msg("Failed to start metrics server")
			os.Exit(1)
		}
	}

	// signer keyring + latest rounds; a missing file (wrong path, unmounted
	// volume) is fatal so the node never starts on an empty keyring/rounds
	state, err := nodestate.OpenFromEnv(ctx, true)
	if err != nil {
		log.Error().Err(err).Msg("Failed to open node state")
		fmt.Fprintln(os.Stderr, "failed to open node state:", err)
		os.Exit(1)
	}
	defer state.Close()

	mb := bus.New(1000)
	var wg sync.WaitGroup

	host, err := libp2pSetup.NewHost(ctx, libp2pSetup.WithHolePunch())
	if err != nil {
		log.Error().Err(err).Msg("Failed to make host")
		os.Exit(1)
	}
	libp2pSetup.RegisterPeerMetrics(host)
	// before the startup sync: records who opens each connection, and which
	// peers drop before Run
	helperApp := helper.New(mb, host)

	ps, err := libp2pSetup.MakePubsub(ctx, host)
	if err != nil {
		log.Error().Err(err).Msg("Failed to make pubsub")
		os.Exit(1)
	}

	var bootPeers []peer.ID // listed by the startup sync; unconnected ones are retried by the helper
	err = retrier.Retry(func() error {
		var syncErr error
		bootPeers, syncErr = libp2pSetup.SyncThroughBootApi(ctx, host)
		return syncErr
	}, 5, 10*time.Second, 30*time.Second)
	if err != nil {
		log.Error().Err(err).Msg("Failed to setup libp2p")
		os.Exit(1)
	}

	isolated := make(chan struct{}) // closed once the network watchdog gives up
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error().Any("panic", r).Msg("panic recovered from network checks")
			}
		}()
		time.Sleep(10 * time.Second) // give some buffer until the app is ready
		ping.Run(ctx)
		exitIsolated(isolated)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		adminErr := admin.Run(ctx, mb)
		if adminErr != nil {
			log.Error().Err(adminErr).Msg("Failed to start admin server")
			os.Exit(1)
		}
	}()

	log.Info().Msg("Syncing orakl config")
	err = admin.SyncOraklConfig(ctx)
	if err != nil {
		log.Error().Err(err).Msg("Failed to sync orakl config")
		os.Exit(1)
	}
	log.Info().Msg("Orakl config synced")

	wg.Add(1)
	go func() {
		defer wg.Done()
		f := fetcher.New(mb)
		fetcherErr := f.Run(ctx)
		if fetcherErr != nil {
			log.Error().Err(fetcherErr).Msg("Failed to start fetcher")
			os.Exit(1)
		}
	}()
	log.Info().Msg("Fetcher started")

	a := aggregator.New(mb, host, ps, state)
	if nodeReporterEnabled() {
		startNodeReporter(ctx, a)
	}
	// cancelled on shutdown: every aggregator stops and resigns
	aggregatorCtx, stopAggregators := context.WithCancel(ctx)
	helperApp.WatchLinks(ps)
	go handOverOnSignal(shutdownSteps{
		stopAggregators: stopAggregators,
		// stops the reconnect worker first: a closed host can't reconnect
		closeHost:       helperApp.CloseHost,
		waitAggregators: a.WaitStopped,
		flushRounds:     a.FlushRounds,
	}, isolated)

	wg.Add(1)
	go func() {
		defer wg.Done()
		aggregatorErr := a.Run(aggregatorCtx)
		// a shutdown during startup fails Run; the hand-over exits
		if aggregatorErr != nil && aggregatorCtx.Err() == nil {
			log.Error().Err(aggregatorErr).Msg("Failed to start aggregator")
			os.Exit(1)
		}
	}()
	log.Info().Msg("Aggregator started")

	helperApp.SeedPending(bootPeers)
	wg.Add(1)
	go func() {
		defer wg.Done()
		libp2pHelperErr := helperApp.Run(ctx)
		if libp2pHelperErr != nil {
			log.Error().Err(libp2pHelperErr).Msg("Failed to start libp2p helper")
			os.Exit(1)
		}
	}()
	log.Info().Msg("libp2p helper started")

	wg.Wait()
}

// nodeReporterEnabled reports whether NODE_REPORTER_ENABLED turns on the
// in-node reporter (default off).
func nodeReporterEnabled() bool {
	enabled, _ := strconv.ParseBool(os.Getenv("NODE_REPORTER_ENABLED"))
	return enabled
}

// startNodeReporter submits the feeds this node leads on-chain. It must run
// before the aggregator starts, so every aggregator gets the hooks. A reporter
// that fails to start is retried; the node keeps aggregating, but while the
// reporter is unhealthy (not running, or its submissions failing) it hands
// the feeds it leads to peers (#2914).
func startNodeReporter(ctx context.Context, a *aggregator.App) {
	r := reporter.NewNodeApp()
	a.OnSubmission = func(data aggregator.SubmissionData, leader bool) {
		r.Ingest(data.Symbol, data.GlobalAggregate.Value, data.GlobalAggregate.Timestamp, data.Proof.Proof, leader)
	}
	a.CanLead = r.Healthy
	// a node that stopped leading a feed stops submitting it at once (#2938)
	r.SetLeads(a.Leads)
	go func() {
		if err := r.RunWithRetry(ctx); err != nil {
			return // ctx done
		}
		log.Info().Msg("In-node reporter started")
	}()
}

// Per-step bounds of the shutdown hand-over; 13 s in all, well under the
// pod's 30 s grace period. Variables for tests.
var (
	resignTimeout    = 5 * time.Second
	closeHostTimeout = 3 * time.Second
	flushTimeout     = 5 * time.Second
)

// shutdownSteps are what handOver runs, in order.
type shutdownSteps struct {
	// cancels every aggregator's Run: each feed's Raft resigns the leader role
	stopAggregators func()
	// peers see the disconnect and drop this node from every feed's topic at
	// once, so each elects without it; the per-feed unsubscribes alone are
	// best-effort and arrive late when many feeds stop together
	closeHost func() error
	// until every aggregator's Run returned, so none produces a round after
	waitAggregators func(context.Context) error
	flushRounds     func(context.Context) error
}

// handOverOnSignal hands over and exits on SIGTERM/SIGINT, or once isolated is
// closed (see exitIsolated).
func handOverOnSignal(steps shutdownSteps, isolated <-chan struct{}) {
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	var sig os.Signal
	select {
	case sig = <-sigCh:
	case <-isolated:
		log.Error().Msg("network lost, handing over")
		handOver(steps)
		os.Exit(1) // restart the container
	}
	log.Info().Str("signal", sig.String()).Msg("shutting down, handing over")
	go func() {
		sig := <-sigCh
		log.Warn().Str("signal", sig.String()).Msg("second signal, exiting without hand-over")
		os.Exit(1)
	}()
	handOver(steps)
	// no state.Close: other goroutines may still write; SQLite (WAL) is
	// consistent on exit, and a round advanced after the flush is covered by
	// the stored+2 restart gap
	os.Exit(0)
}

// isolatedExitTimeout bounds exitIsolated, just above the hand-over's 13 s.
// Variable for tests.
var isolatedExitTimeout = 15 * time.Second

// exitIsolated restarts a node that lost its network: handOverOnSignal hands
// over and exits. It exits by itself if that hangs or, during startup, isn't
// running yet. A hand-over already started by a signal has time to finish.
func exitIsolated(isolated chan<- struct{}) {
	close(isolated)
	time.Sleep(isolatedExitTimeout)
	log.Error().Dur("timeout", isolatedExitTimeout).Msg("network lost, exiting without a finished hand-over")
	os.Exit(1)
}

// handOver gives up every feed this node leads, so peers take over within
// about a second instead of timing it out: it stops the aggregators (each
// resigns), closes the libp2p host at once so peers see the disconnect and
// elect without this node, waits until no aggregator can produce a round, then
// persists rounds (local) so the next start continues after the last used one.
// Waiting for the aggregators before the close kept peers without a leader for
// that long (#2817). Each step is bounded and the next runs regardless. The
// node's network path must outlive the close, or the disconnect only reaches
// the peers once their connection times out.
func handOver(steps shutdownSteps) {
	start := time.Now()

	steps.stopAggregators()

	closed := make(chan error, 1)
	go func() { closed <- steps.closeHost() }()
	select {
	case err := <-closed:
		if err != nil {
			log.Error().Err(err).Msg("failed to close libp2p host on shutdown")
		}
	case <-time.After(closeHostTimeout):
		log.Error().Dur("timeout", closeHostTimeout).Msg("libp2p host not closed on shutdown")
	}
	hostClosed := time.Since(start)

	waitStart := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), resignTimeout)
	if err := steps.waitAggregators(ctx); err != nil {
		log.Error().Err(err).Msg("aggregators still running at shutdown")
	}
	cancel()
	resigned := time.Since(start)
	aggregatorsWait := time.Since(waitStart)

	ctx, cancel = context.WithTimeout(context.Background(), flushTimeout)
	if err := steps.flushRounds(ctx); err != nil {
		log.Error().Err(err).Msg("failed to persist rounds on shutdown")
	}
	cancel()

	// a log, not a metric: the process exits before another scrape
	log.Info().
		Dur("resigned", resigned).
		Dur("hostClosed", hostClosed).
		Dur("aggregatorsWait", aggregatorsWait).
		Dur("total", time.Since(start)).
		Msg("shutdown hand-over done")
}
