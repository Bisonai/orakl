package main

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/rs/zerolog/log"

	"bisonai.com/orakl/node/pkg/checker"
	"bisonai.com/orakl/node/pkg/checker/balance"
	"bisonai.com/orakl/node/pkg/checker/dal"
	"bisonai.com/orakl/node/pkg/checker/health"
	"bisonai.com/orakl/node/pkg/checker/onchain"
	"bisonai.com/orakl/node/pkg/checker/peers"
	"bisonai.com/orakl/node/pkg/checker/price"
	"bisonai.com/orakl/node/pkg/checker/signer"
	"bisonai.com/orakl/node/pkg/secrets"
	"bisonai.com/orakl/node/pkg/utils/buildinfo"
	"bisonai.com/orakl/node/pkg/utils/loginit"
)

func main() {
	ctx := context.Background()

	loginit.InitZeroLog()
	buildinfo.Register("sentinel")

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		port := os.Getenv("POR_PORT")
		if port == "" {
			port = "3000"
		}

		http.HandleFunc("/api/v1", func(w http.ResponseWriter, r *http.Request) {
			// Respond with a simple string
			_, err := w.Write([]byte(buildinfo.Root("Orakl Sentinel")))
			if err != nil {
				log.Error().Err(err).Msg("failed to write response")
			}
		})

		http.HandleFunc("GET /api/v1/version", buildinfo.HTTPHandler)
		http.Handle("/metrics", promhttp.Handler())

		if err := http.ListenAndServe(":"+port, nil); err != nil {
			log.Fatal().Err(err).Msg("failed to start http server")
		}
	}()

	// A failing checker is restarted and counted (see checker.Run) and never
	// stops the others; only a config error at startup exits.
	run := func(name string, start func(context.Context) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := checker.Run(ctx, name, start); err != nil {
				log.Error().Err(err).Str("checker", name).Msg("error starting checker")
				os.Exit(1)
			}
		}()
		log.Info().Str("checker", name).Msg("checker started")
	}

	run("balance", balance.Start)
	run("health", health.Start)
	run("signer", signer.Start)
	run("peers", func(context.Context) error { return peers.Start() })
	run(dal.CheckerName, dal.Start)

	runOnchainChecker, _ := strconv.ParseBool(os.Getenv("RUN_ONCHAIN_CHECKER"))
	if runOnchainChecker {
		run(onchain.CheckerName, onchain.Start)
	}

	runPriceChecker, _ := strconv.ParseBool(os.Getenv("RUN_PRICE_CHECKER"))
	if runPriceChecker {
		dalApiKey := secrets.GetSecret("DAL_API_KEY")
		trackingPairsRaw := os.Getenv("PRICE_CHECK_PAIRS")
		trackingPairs := strings.Split(trackingPairsRaw, ",")
		for i := range trackingPairs {
			trackingPairs[i] = strings.TrimSpace(trackingPairs[i])
		}

		thresholdRaw := os.Getenv("PRICE_DIFF_THRESHOLD")
		threshold, err := strconv.ParseFloat(thresholdRaw, 64)
		if err != nil {
			log.Error().Err(err).Msg("error parsing price diff threshold, using default")
			threshold = 0
		}

		run(price.CheckerName, func(ctx context.Context) error {
			return price.Start(
				ctx,
				price.WithDalApiKey(dalApiKey),
				price.WithTrackingPairs(trackingPairs),
				price.WithpriceDiffThreshold(threshold),
			)
		})
	}

	wg.Wait()
}
