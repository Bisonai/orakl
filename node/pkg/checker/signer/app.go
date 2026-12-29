package signer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"bisonai.com/orakl/node/pkg/checker"
	"github.com/rs/zerolog/log"
)

type RegisteredSigner struct {
	Name    string
	Address string
	Exp     time.Time
}

var signerCheckInterval time.Duration
var jsonRpcUrl string
var submissionProxyContractAddr string

// lastSigners is the signer list of the last successful read; only check() uses it.
var lastSigners []string

// defaultSignerCheckInterval keeps the exported signer list fresh after a key
// rotation; each check is one list read plus one read per signer.
const defaultSignerCheckInterval = time.Hour

// readTimeout bounds each chain read so a hung RPC can't stall the checker forever.
const readTimeout = 30 * time.Second

// Seams for unit tests; production code uses the real chain reads.
var (
	getSignerAddresses            = GetSignerAddresses
	extractExpirationFromContract = ExtractExpirationFromContract
)

func setUp(ctx context.Context) error {
	signerCheckInterval = parseSignerCheckInterval(os.Getenv("SIGNER_CHECK_INTERVAL"))

	jsonRpcUrl = os.Getenv("JSON_RPC_URL")
	if jsonRpcUrl == "" {
		return fmt.Errorf("%w: JSON_RPC_URL not found", checker.ErrConfig)
	}

	submissionProxyContractAddr = os.Getenv("SUBMISSION_PROXY_CONTRACT")
	if submissionProxyContractAddr == "" {
		return fmt.Errorf("%w: SUBMISSION_PROXY_CONTRACT not found", checker.ErrConfig)
	}

	return nil
}

// parseSignerCheckInterval returns the SIGNER_CHECK_INTERVAL override, or the
// default when it is unset, invalid or non-positive.
func parseSignerCheckInterval(raw string) time.Duration {
	if raw == "" {
		log.Info().Msgf("Using default signer check interval of %s", defaultSignerCheckInterval)
		return defaultSignerCheckInterval
	}
	interval, err := time.ParseDuration(raw)
	if err == nil && interval <= 0 {
		// time.NewTicker panics on non-positive intervals.
		err = fmt.Errorf("non-positive interval %s", interval)
	}
	if err != nil {
		log.Warn().Err(err).Msgf("Invalid SIGNER_CHECK_INTERVAL, using default signer check interval of %s", defaultSignerCheckInterval)
		return defaultSignerCheckInterval
	}
	return interval
}

func Start(ctx context.Context) error {
	if err := setUp(ctx); err != nil {
		return err
	}

	log.Info().Msg("Starting signer expiration checker")
	checkTicker := time.NewTicker(signerCheckInterval)
	defer checkTicker.Stop()

	// check never fails: read errors are counted and retried on the next tick.
	check(ctx)

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-checkTicker.C:
			check(ctx)
		}
	}
}

// check exports signer expirations; alerts are Prometheus rules on orakl_signer_*.
func check(ctx context.Context) {
	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	signerAddresses, err := getSignerAddresses(readCtx, jsonRpcUrl, submissionProxyContractAddr)
	cancel()
	if err != nil {
		// Transient RPC errors must not exit sentinel: count and retry on the next tick.
		log.Error().Err(err).Msg("Failed to get signer addresses")
		errorsCounter.Inc()
		return
	}
	log.Debug().Msgf("Signer addresses: %v", signerAddresses)
	if len(signerAddresses) == 0 {
		log.Warn().Msg("No signer addresses returned")
	}

	// Drop only signers no longer registered. The others keep their last good
	// expiry until re-read, so a failed read or a scrape mid-check can't hide them.
	for _, signerAddress := range lastSigners {
		if !slices.Contains(signerAddresses, signerAddress) {
			expiryGauge.DeleteLabelValues(signerAddress)
		}
	}
	lastSigners = signerAddresses
	countGauge.Set(float64(len(signerAddresses)))

	failed := false
	for _, signerAddress := range signerAddresses {
		readCtx, cancel := context.WithTimeout(ctx, readTimeout)
		exp, err := extractExpirationFromContract(readCtx, jsonRpcUrl, submissionProxyContractAddr, signerAddress)
		cancel()
		if err == nil && exp == nil {
			err = errors.New("nil expiration returned")
		}
		if err != nil {
			log.Error().Err(err).Msg(fmt.Sprintf("Failed to extract expiration for signer: %s", signerAddress))
			errorsCounter.Inc()
			failed = true
			continue
		}
		log.Debug().Msgf("Signer: %s, Expiration: %s", signerAddress, exp.String())
		expiryGauge.WithLabelValues(signerAddress).Set(float64(exp.Unix()))
	}
	if !failed {
		recordLastSuccess(time.Now())
	}
}
