package checker

import (
	"fmt"
	"net/url"
	"os"
	"time"

	"github.com/rs/zerolog/log"
)

// Interval returns the check interval set in env, or def when it is unset,
// invalid or not positive (time.NewTicker panics on those).
func Interval(env string, def time.Duration) time.Duration {
	raw := os.Getenv(env)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Warn().Str("env", env).Str("value", raw).Dur("default", def).Msg("invalid check interval, using default")
		return def
	}
	return d
}

// RPCURL returns JSON_RPC_URL, or ErrConfig when it is missing or not an
// http(s) / ws(s) URL. The error leaves the value out: it may hold an API key.
func RPCURL() (string, error) {
	raw := os.Getenv("JSON_RPC_URL")
	if raw == "" {
		return "", fmt.Errorf("%w: JSON_RPC_URL not found", ErrConfig)
	}
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		switch u.Scheme {
		case "http", "https", "ws", "wss":
			return raw, nil
		}
	}
	return "", fmt.Errorf("%w: JSON_RPC_URL is not a valid http(s) or ws(s) URL", ErrConfig)
}
