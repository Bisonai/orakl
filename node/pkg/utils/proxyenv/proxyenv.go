// Package proxyenv reads the node's proxy settings from the environment.
//
// PROXIES (preferred) is one comma-separated list of forward proxies,
// "http://host:port,...", used by both the HTTP fetcher and the websocket
// fetchers. "ws://" is accepted as an alias of "http://": the proxy is always
// spoken to in plain HTTP, the target (ws/wss, http/https) comes from the
// feed's own URL. Feed "location" values are ignored in this mode.
//
// Legacy, only while PROXIES is unset: FETCHER_PROXIES
// ("[location=]protocol://host:port,...", location-tagged entries serve only
// feeds with that location) for the HTTP fetcher and WS_PROXY (one URL) for
// websockets. Kept so a new image behaves exactly like the old one until the
// deployment switches to PROXIES.
package proxyenv

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
)

const (
	EnvProxies               = "PROXIES"
	EnvLegacyFetcherProxies  = "FETCHER_PROXIES"
	EnvLegacyWebsocketProxy  = "WS_PROXY"
	schemeHTTP               = "http"
	schemeWebsocketAliasHTTP = "ws"
)

// Entry is one proxy. Location is set only for legacy FETCHER_PROXIES entries
// with a "location=" prefix.
type Entry struct {
	Protocol string
	Host     string
	Port     int
	Location *string
}

// URL returns protocol://host:port.
func (e Entry) URL() string {
	return fmt.Sprintf("%s://%s:%d", e.Protocol, e.Host, e.Port)
}

// Unified reports whether PROXIES is set (non-empty).
func Unified() bool {
	return strings.TrimSpace(os.Getenv(EnvProxies)) != ""
}

// HTTP returns the proxies for the HTTP fetcher: PROXIES if set, else the
// legacy FETCHER_PROXIES. Nil means fetch directly.
func HTTP() ([]Entry, error) {
	if Unified() {
		return parseUnified(os.Getenv(EnvProxies))
	}
	return parseLegacy(EnvLegacyFetcherProxies, os.Getenv(EnvLegacyFetcherProxies))
}

// Websocket returns the proxy URLs for websocket connections: PROXIES if set,
// else the legacy WS_PROXY. Nil means connect directly.
func Websocket() ([]string, error) {
	if Unified() {
		entries, err := parseUnified(os.Getenv(EnvProxies))
		if err != nil {
			return nil, err
		}
		urls := make([]string, 0, len(entries))
		for _, e := range entries {
			urls = append(urls, e.URL())
		}
		return urls, nil
	}
	if p := strings.TrimSpace(os.Getenv(EnvLegacyWebsocketProxy)); p != "" {
		return []string{p}, nil
	}
	return nil, nil
}

// parseUnified parses PROXIES: http:// (or ws://) entries, no locations.
func parseUnified(raw string) ([]Entry, error) {
	entries, err := parse(EnvProxies, raw, false)
	if err != nil {
		return nil, err
	}
	for i := range entries {
		switch entries[i].Protocol {
		case schemeHTTP:
		case schemeWebsocketAliasHTTP:
			entries[i].Protocol = schemeHTTP
		default:
			return nil, fmt.Errorf("%s: unsupported scheme %q in %s, want http://host:port",
				EnvProxies, entries[i].Protocol, entries[i].URL())
		}
	}
	return entries, nil
}

// parseLegacy parses FETCHER_PROXIES exactly as before PROXIES existed.
func parseLegacy(env, raw string) ([]Entry, error) {
	return parse(env, raw, true)
}

// parse splits a comma-separated proxy list; empty entries (e.g. a trailing
// comma) are skipped, unset or empty means no proxies.
func parse(env, raw string, allowLocation bool) ([]Entry, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var entries []Entry
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		var location *string
		if loc, rest, ok := strings.Cut(entry, "="); ok {
			if !allowLocation {
				return nil, fmt.Errorf("%s: %q: no location prefix here (feed locations are ignored with %s)", env, entry, EnvProxies)
			}
			loc = strings.TrimSpace(loc)
			if loc == "" {
				return nil, fmt.Errorf("%s: empty location in proxy %q", env, entry)
			}
			location = &loc
			entry = strings.TrimSpace(rest)
		}
		u, err := url.Parse(entry)
		if err != nil || u.Scheme == "" || u.Hostname() == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
			want := "protocol://host:port"
			if allowLocation {
				want = "[location=]" + want
			}
			return nil, fmt.Errorf("%s: invalid proxy %q, want %s", env, entry, want)
		}
		port, err := strconv.Atoi(u.Port())
		if err != nil || port <= 0 || port > 65535 {
			return nil, fmt.Errorf("%s: invalid port in proxy %q", env, entry)
		}
		host := u.Hostname()
		if strings.Contains(host, ":") {
			host = "[" + host + "]" // IPv6, so the URL stays parseable
		}
		entries = append(entries, Entry{Protocol: u.Scheme, Host: host, Port: port, Location: location})
	}
	return entries, nil
}
