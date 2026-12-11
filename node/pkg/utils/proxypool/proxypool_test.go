package proxypool

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"testing"

	"bisonai.com/orakl/node/pkg/utils/request"
	"github.com/stretchr/testify/assert"
)

var urls = []string{"http://10.0.0.1:4000", "http://10.0.0.2:4000", "http://10.0.0.3:4000"}

func TestGet(t *testing.T) {
	assert.Nil(t, Get("t/none", nil))
	var nilPool *Pool
	assert.Equal(t, "", nilPool.Current()) // direct
	nilPool.Fail("x", nil)                 // no panic

	p := Get("t/get", urls)
	assert.Same(t, p, Get("t/get", urls), "same key = same pool (state survives refreshes)")
	assert.Contains(t, urls, p.Current())

	// changed list (not expected at runtime) = fresh pool
	assert.NotSame(t, p, Get("t/get", urls[:2]))
}

// The start proxy depends only on the key, and keys spread over all proxies.
func TestStartIsStableAndSpread(t *testing.T) {
	seen := map[string]int{}
	for i := 0; i < 60; i++ {
		key := fmt.Sprintf("t/spread-%d", i)
		first := Get(key, urls).Current()
		mu.Lock()
		delete(pools, key) // as after a restart
		mu.Unlock()
		assert.Equal(t, first, Get(key, urls).Current(), key)
		seen[first]++
	}
	assert.Len(t, seen, len(urls))
}

func TestFail(t *testing.T) {
	p := Get("t/fail", urls)
	start := p.Current()

	p.Fail("http://not-current:1", errors.New("x"))
	assert.Equal(t, start, p.Current(), "failure of a non-current proxy is ignored")

	seen := []string{start}
	for i := 1; i < len(urls); i++ {
		p.Fail(p.Current(), errors.New("down"))
		seen = append(seen, p.Current())
	}
	assert.ElementsMatch(t, urls, seen, "visits every proxy once")
	p.Fail(p.Current(), errors.New("down"))
	assert.Equal(t, start, p.Current(), "wraps around")

	// two callers failing the same proxy move it once
	cur := p.Current()
	p.Fail(cur, nil)
	next := p.Current()
	p.Fail(cur, nil)
	assert.Equal(t, next, p.Current())

	single := Get("t/single", urls[:1])
	single.Fail(urls[0], nil)
	assert.Equal(t, urls[0], single.Current())
}

func TestIsProxyFault(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{&net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		{fmt.Errorf("wrapped: %w", &request.StatusError{Code: 403}), true},
		{&request.StatusError{Code: 407}, true},
		{&request.StatusError{Code: 429}, true},
		{&request.StatusError{Code: 502}, true},
		{&request.StatusError{Code: 404}, false},
		{&request.StatusError{Code: 400}, false},
		{&json.SyntaxError{}, false},
		{&json.UnmarshalTypeError{}, false},
	} {
		assert.Equal(t, tc.want, IsProxyFault(tc.err), "%v", tc.err)
	}
}
