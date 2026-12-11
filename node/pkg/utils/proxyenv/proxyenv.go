// Package proxyenv reads the node's proxy settings from the environment.
//
// PROXIES is one comma-separated list of forward proxies, "http://host:port,...",
// used by both the HTTP fetcher and the websocket fetchers. "ws://" is accepted
// as an alias of "http://": the proxy is always spoken to in plain HTTP, the
// target (ws/wss, http/https) comes from the feed's own URL. Unset or empty
// means connect directly.
//
// The removed FETCHER_PROXIES / WS_PROXY are rejected, so a stale deployment
// fails at startup instead of silently fetching without a proxy.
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
	schemeHTTP               = "http"
	schemeWebsocketAliasHTTP = "ws"
)

// removedEnvs were replaced by PROXIES (orakl#3099).
var removedEnvs = []string{"FETCHER_PROXIES", "WS_PROXY"}

// Entry is one proxy.
type Entry struct {
	Protocol string
	Host     string
	Port     int
}

// URL returns protocol://host:port.
func (e Entry) URL() string {
	return fmt.Sprintf("%s://%s:%d", e.Protocol, e.Host, e.Port)
}

// HTTP returns the proxies from PROXIES. Nil means fetch directly.
func HTTP() ([]Entry, error) {
	for _, env := range removedEnvs {
		if strings.TrimSpace(os.Getenv(env)) != "" {
			return nil, fmt.Errorf("%s is no longer supported, use %s=http://host:port,...", env, EnvProxies)
		}
	}
	return parse(os.Getenv(EnvProxies))
}

// Websocket returns the proxy URLs from PROXIES. Nil means connect directly.
func Websocket() ([]string, error) {
	entries, err := HTTP()
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	urls := make([]string, 0, len(entries))
	for _, e := range entries {
		urls = append(urls, e.URL())
	}
	return urls, nil
}

// parse splits PROXIES into http:// (or ws://) entries; empty entries (e.g. a
// trailing comma) are skipped, unset or empty means no proxies.
func parse(raw string) ([]Entry, error) {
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
		u, err := url.Parse(entry)
		if err != nil || u.Scheme == "" || u.Hostname() == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
			return nil, fmt.Errorf("%s: invalid proxy %q, want http://host:port", EnvProxies, entry)
		}
		switch u.Scheme {
		case schemeHTTP, schemeWebsocketAliasHTTP:
		default:
			return nil, fmt.Errorf("%s: unsupported scheme %q in %q, want http://host:port", EnvProxies, u.Scheme, entry)
		}
		port, err := strconv.Atoi(u.Port())
		if err != nil || port <= 0 || port > 65535 {
			return nil, fmt.Errorf("%s: invalid port in proxy %q", EnvProxies, entry)
		}
		host := u.Hostname()
		if strings.Contains(host, ":") {
			host = "[" + host + "]" // IPv6, so the URL stays parseable
		}
		entries = append(entries, Entry{Protocol: schemeHTTP, Host: host, Port: port})
	}
	return entries, nil
}
