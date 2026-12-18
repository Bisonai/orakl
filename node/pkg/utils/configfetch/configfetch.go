// Package configfetch fetches orakl-config files (e.g. mainnet_feeds.json,
// config/mainnet/AAPL-USD.json) with retries.
//
// Config is read through the GitHub contents API with a GitHub App token (see
// github.go). Environment: CONFIG_GITHUB_APP_CLIENT_ID,
// CONFIG_GITHUB_INSTALLATION_ID, CONFIG_GITHUB_APP_KEY (required) and
// CONFIG_GITHUB_REF (optional). Fetch fails when the App is not configured.
package configfetch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	errorsentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/utils/request"

	"github.com/rs/zerolog/log"
)

// Retry policy (worst case ~63s: 3 rounds x (10s token mint + 10s GET) + 1s +
// 2s backoff, plus up to 25% jitter). Package vars so tests can shrink them.
var (
	rounds  = 3
	backoff = 1 * time.Second // doubled after each failed round
	timeout = 10 * time.Second
)

// FeedsPath is the path of the chain's feeds bundle.
func FeedsPath(chain string) string {
	return "/" + chain + "_feeds.json"
}

// URL is the URL path is fetched from (for logs).
func URL(path string) string {
	return githubContentsURL(path)
}

// Get fetches path and decodes it as JSON into T.
func Get[T any](ctx context.Context, path string) (T, error) {
	var out T
	body, err := Fetch(ctx, path)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("decode config %s: %w", path, err)
	}
	return out, nil
}

// Fetch returns the raw body of path (which must start with "/"). Rounds
// repeat with backoff while the failure is transient (network error, timeout,
// HTTP 5xx/408/429). A body that is not valid JSON is a failure.
func Fetch(ctx context.Context, path string) ([]byte, error) {
	if !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("invalid config path %q", path)
	}
	app, err := githubFromEnv()
	if err != nil {
		return nil, err
	}
	endpoint := githubContentsURL(path)
	wait := backoff
	var lastErr error
	round := 1
	for ; ; round++ {
		body, retryable, err := fetchOnce(ctx, endpoint, app)
		if err == nil {
			return body, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		log.Warn().Err(err).Int("round", round).Int("rounds", rounds).Str("url", endpoint).Msg("Failed to fetch config")
		lastErr = fmt.Errorf("%s: %w", endpoint, err)
		if !retryable || round >= rounds {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(withJitter(wait)):
		}
		wait *= 2
	}

	return nil, fmt.Errorf("fetch config %s failed (round %d/%d): %w", path, round, rounds, lastErr)
}

// fetchOnce performs a single GET authenticated with app's token. retryable
// reports whether the failure is transient.
func fetchOnce(ctx context.Context, endpoint string, app *githubApp) (body []byte, retryable bool, err error) {
	headers, r, err := app.headers(ctx)
	if err != nil {
		return nil, r, err
	}
	resp, err := request.RequestRaw(
		request.WithContext(ctx),
		request.WithEndpoint(endpoint),
		request.WithTimeout(timeout),
		request.WithHeaders(headers))
	if err != nil {
		return nil, true, err
	}
	defer func() {
		// Drain so the keep-alive connection can be reused by the next attempt.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusUnauthorized {
		// Token revoked or expired early: mint a new one next round.
		app.invalidate()
		return nil, true, fmt.Errorf("%w: status %d", errorsentinel.ErrRequestStatusNotOk, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, isRetryableStatus(resp.StatusCode), fmt.Errorf("%w: status %d", errorsentinel.ErrRequestStatusNotOk, resp.StatusCode)
	}

	body, err = io.ReadAll(resp.Body)
	if err != nil {
		return nil, true, err
	}
	if !json.Valid(body) {
		const maxSnippet = 200
		snippet := body
		if len(snippet) > maxSnippet {
			snippet = snippet[:maxSnippet]
		}
		return nil, false, fmt.Errorf("invalid JSON (body: %q)", snippet)
	}
	return body, false, nil
}

func isRetryableStatus(code int) bool {
	return code >= 500 || code == http.StatusRequestTimeout || code == http.StatusTooManyRequests
}

// withJitter adds up to 25% random jitter so replicas restarting together
// don't retry in lockstep.
func withJitter(d time.Duration) time.Duration {
	if d < 4 {
		return d
	}
	return d + rand.N(d/4)
}
