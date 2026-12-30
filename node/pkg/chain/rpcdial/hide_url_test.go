package rpcdial

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Short and without a digit: the log masking by key shape (loginit) misses it.
const fakeKey = "fake-api-key"

func blockNumber(ctx context.Context, rawurl string) error {
	c, err := DialContext(ctx, rawurl)
	if err != nil {
		return err
	}
	defer c.Close()
	var res string
	return c.CallContext(ctx, &res, "klay_blockNumber")
}

func assertNoKey(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	for e := err; e != nil; e = errors.Unwrap(e) {
		assert.NotContains(t, e.Error(), fakeKey)
		var uerr *url.Error
		if errors.As(e, &uerr) {
			assert.NotContains(t, uerr.URL, fakeKey)
		}
	}
}

func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.URL
}

func closedAddr(t *testing.T) string {
	t.Helper()
	s := httptest.NewServer(http.NotFoundHandler())
	s.Close()
	return strings.TrimPrefix(s.URL, "http://")
}

func TestErrorsHideURL(t *testing.T) {
	reply := func(status int, location, body string) func(*testing.T) string {
		return func(t *testing.T) string {
			return serve(t, func(w http.ResponseWriter, _ *http.Request) {
				if location != "" {
					w.Header().Set("Location", location)
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, body)
			})
		}
	}
	for name, tc := range map[string]struct {
		base func(*testing.T) string
		want string // kept in the error
	}{
		"http refused": {func(t *testing.T) string { return "http://" + closedAddr(t) }, "http://127.0.0.1"},
		"ws refused":   {func(t *testing.T) string { return "ws://" + closedAddr(t) }, "connection refused"},
		"ws handshake": {func(t *testing.T) string {
			return strings.Replace(reply(http.StatusForbidden, "", fakeKey)(t), "http", "ws", 1)
		}, "403"},
		"dropped": {func(t *testing.T) string {
			return serve(t, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
		}, "EOF"},
		"status, body kept":        {reply(http.StatusTooManyRequests, "", "slow down, see /docs"), "429 Too Many Requests slow down, see /docs"},
		"redirect 301":             {reply(http.StatusMovedPermanently, "/v2/"+fakeKey, `<a href="/v2/`+fakeKey+`">`), "301"},
		"redirect 302":             {reply(http.StatusFound, "http://host.invalid/v1/"+fakeKey, "Found http://host.invalid/v1/"+fakeKey), "302"},
		"redirect 307":             {reply(http.StatusTemporaryRedirect, "/v2/"+fakeKey, "see /v2/"+fakeKey), "307"},
		"redirect to a broken url": {reply(http.StatusFound, "http://host.invalid:"+fakeKey+"/", ""), "302"},
	} {
		t.Run(name, func(t *testing.T) {
			err := blockNumber(context.Background(), tc.base(t)+"/v1/"+fakeKey+"?auth="+fakeKey)
			assertNoKey(t, err)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestMalformedURLHidden(t *testing.T) {
	for _, rawurl := range []string{
		"https://host.invalid:" + fakeKey + "/",
		"wss://host.invalid/" + fakeKey + "\x7f",
		"http:host.invalid/" + fakeKey,
		"wss:host.invalid/" + fakeKey,
		"host.invalid/v1/" + fakeKey, // dialed as an IPC path
	} {
		assertNoKey(t, blockNumber(context.Background(), rawurl))
	}
}

// Callers classify errors with errors.Is / errors.As.
func TestErrorChainKept(t *testing.T) {
	release := make(chan struct{})
	slow := serve(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) }) // before the server closes

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := blockNumber(ctx, slow+"/v1/"+fakeKey)
	assertNoKey(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)

	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	err = blockNumber(ctx, slow+"/v1/"+fakeKey)
	assertNoKey(t, err)
	assert.ErrorIs(t, err, context.Canceled)

	var uerr *url.Error
	assert.ErrorAs(t, blockNumber(context.Background(), "http://"+closedAddr(t)+"/"+fakeKey), &uerr)
}

func TestIPv6Zone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := blockNumber(ctx, "http://[fe80::1%25eth0]:8551/v1/"+fakeKey)
	assertNoKey(t, err)
	assert.ErrorIs(t, err, context.Canceled) // the URL is valid: only ctx fails
	assert.ErrorContains(t, err, "http://[fe80::1%25eth0]:8551")
}

// The server must still get the full path, query, headers, credentials and
// body, over one kept-alive connection.
func TestRequestUnchanged(t *testing.T) {
	type seen struct{ uri, host, user, pass, body, custom, conn string }
	got := make(chan seen, 2)
	base := serve(t, func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()
		body, _ := io.ReadAll(r.Body)
		got <- seen{r.RequestURI, r.Host, user, pass, string(body), r.Header.Get("X-Custom"), r.RemoteAddr}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":"0x1"}`)
	})
	host := strings.TrimPrefix(base, "http://")

	c, err := DialContext(context.Background(), "http://user:p%40ss@"+host+"/v1/a%2Fb/"+fakeKey+"?auth="+fakeKey+"&x=1")
	require.NoError(t, err)
	defer c.Close()
	c.SetHeader("X-Custom", "v")
	var res string
	require.NoError(t, c.Call(&res, "klay_blockNumber"))
	s := <-got
	assert.Equal(t, "/v1/a%2Fb/"+fakeKey+"?auth="+fakeKey+"&x=1", s.uri)
	assert.Equal(t, host, s.host)
	assert.Equal(t, "user", s.user)
	assert.Equal(t, "p@ss", s.pass)
	assert.Contains(t, s.body, "klay_blockNumber")
	assert.Equal(t, "v", s.custom)

	// a header set by the caller wins over the userinfo, as in http.Client
	c.SetHeader("Authorization", "Bearer t")
	require.NoError(t, c.Call(&res, "klay_blockNumber"))
	s2 := <-got
	assert.Empty(t, s2.user)
	assert.Equal(t, s.conn, s2.conn)
}

// The request DialContext's client sends keeps GetBody (HTTP/2 GOAWAY replay)
// and the caller's context (deadline).
func TestEndpointKeepsGetBody(t *testing.T) {
	base := &captureRoundTripper{}
	u, err := url.Parse("https://example.com/v1/" + fakeKey)
	require.NoError(t, err)
	hc := &http.Client{Transport: endpointRoundTripper{base: getBodyRoundTripper{base: base}, endpoint: u}}
	req := newKaiaStyleRequest(t, []byte(`{"id":1}`))
	resp, err := hc.Do(req)
	require.NoError(t, err)
	resp.Body.Close()

	assert.Equal(t, u.String(), base.got.URL.String())
	assert.Equal(t, req.Context(), base.got.Context())
	assert.Equal(t, req.ContentLength, base.got.ContentLength)
	require.NotNil(t, base.got.GetBody)
	for range 2 {
		r, err := base.got.GetBody()
		require.NoError(t, err)
		body, _ := io.ReadAll(r)
		assert.Equal(t, `{"id":1}`, string(body))
	}
}
