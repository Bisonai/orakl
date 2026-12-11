// Package proxypool picks the forward proxy (from PROXIES) a key uses and
// fails over to the next one when it stops working.
//
// A key is an exchange's websocket fetcher ("ws/<provider>") or a REST host
// ("http/<host>"). It sticks to one proxy, so the exchange sees one stable
// source IP, and starts at hash(key) % n, which spreads keys over the proxies
// the same way after every restart. Fail moves the key to the next proxy, e.g.
// when the proxy is down or the exchange blocks that proxy's IP (403). There
// is no fail-back: a key stays on the proxy that works until it fails too.
//
// Pools live for the whole process, so failover state survives config
// refreshes (which rebuild the fetchers).
package proxypool

import (
	"encoding/json"
	"errors"
	"hash/fnv"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"

	"bisonai.com/orakl/node/pkg/metrics"
	"bisonai.com/orakl/node/pkg/utils/request"
	"github.com/rs/zerolog/log"
)

// Pool is one key's proxies. A nil Pool means connect directly.
type Pool struct {
	key  string
	urls []string
	idx  atomic.Uint32
}

var (
	mu    sync.Mutex
	pools = map[string]*Pool{}
)

// Get returns key's pool over urls, creating it on first use. Nil if urls is
// empty (connect directly).
func Get(key string, urls []string) *Pool {
	if len(urls) == 0 {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	if p, ok := pools[key]; ok && slices.Equal(p.urls, urls) {
		return p
	}
	p := &Pool{key: key, urls: slices.Clone(urls)}
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	p.idx.Store(h.Sum32() % uint32(len(urls)))
	if old, ok := pools[key]; ok {
		metrics.SetProxyCurrent(key, old.Current(), "")
	}
	pools[key] = p
	metrics.SetProxyCurrent(key, "", p.Current())
	return p
}

// Current is the proxy URL to use now; "" for a nil Pool (direct).
func (p *Pool) Current() string {
	if p == nil {
		return ""
	}
	return p.urls[p.idx.Load()]
}

// Fail reports that url did not work for this key (err is only logged). If
// url is still the current proxy, the key moves to the next one; concurrent
// failures of the same proxy move it once. No-op with a single proxy.
func (p *Pool) Fail(url string, err error) {
	if p == nil || len(p.urls) < 2 {
		return
	}
	cur := p.idx.Load()
	if p.urls[cur] != url {
		return
	}
	next := (cur + 1) % uint32(len(p.urls))
	if !p.idx.CompareAndSwap(cur, next) {
		return
	}
	metrics.ProxyFailover(p.key)
	metrics.SetProxyCurrent(p.key, url, p.urls[next])
	log.Warn().Err(err).Str("pool", p.key).Str("from", url).Str("to", p.urls[next]).Msg("proxy failover")
}

// IsProxyFault reports whether a REST error may be the proxy's or its IP's
// fault, so another proxy may succeed: transport errors (proxy down, timeout)
// and 403 / 407 / 429 / 5xx responses. Other statuses (e.g. 404 for one bad
// feed URL) and decode errors keep the current proxy.
func IsProxyFault(err error) bool {
	if err == nil {
		return false
	}
	var status *request.StatusError
	if !errors.As(err, &status) {
		var syntax *json.SyntaxError
		var typ *json.UnmarshalTypeError
		return !errors.As(err, &syntax) && !errors.As(err, &typ)
	}
	switch {
	case status.Code == http.StatusForbidden,
		status.Code == http.StatusProxyAuthRequired,
		status.Code == http.StatusTooManyRequests,
		status.Code >= 500:
		return true
	}
	return false
}
