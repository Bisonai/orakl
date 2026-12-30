package rpcdial

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
)

const (
	redacted = "***"
	// minSecretLen: shorter URL parts ("v1", "rpc") are ordinary words
	minSecretLen = 8
	maxErrorBody = 64 << 10
)

var (
	errParse = errors.New("rpc url cannot be parsed")
	errDial  = errors.New("rpc url is not http(s) or ws(s), or its IPC endpoint cannot be dialed")
)

// endpointRoundTripper sends every request to endpoint. The client above it
// only knows scheme://host, so the errors of net/http, which quote the request
// URL, cannot contain the path, query or userinfo (RPC providers put the API
// key there) and need no rewriting: errors.Is / errors.As work as before.
type endpointRoundTripper struct {
	base     http.RoundTripper
	endpoint *url.URL
}

func (rt endpointRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	u := *rt.endpoint
	u.User = nil
	out.URL = &u
	if user := rt.endpoint.User; user != nil { // http.Client does this for a URL it knows
		pass, _ := user.Password()
		out.SetBasicAuth(user.Username(), pass)
	}
	resp, err := rt.base.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	resp.Request = req
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Without Location a redirect is returned as a plain non-2xx reply. It was
		// never useful (a POST is followed as a GET) and its target may quote the key.
		resp.Header.Del("Location")
		// the rpc client puts this body in its error
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		resp.Body.Close()
		body = []byte(rt.redactor().Replace(string(body)))
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
	}
	return resp, nil
}

// redactor masks what a server may echo of the endpoint: the request path with
// query, and each longer path segment and query value.
func (rt endpointRoundTripper) redactor() *strings.Replacer {
	var pairs []string
	if uri := rt.endpoint.RequestURI(); len(uri) >= minSecretLen {
		pairs = append(pairs, uri, "/"+redacted)
	}
	parts := strings.Split(rt.endpoint.Path, "/")
	for name, values := range rt.endpoint.Query() {
		parts = append(append(parts, name), values...)
	}
	for _, p := range parts {
		if len(p) >= minSecretLen {
			pairs = append(pairs, p, redacted)
		}
	}
	return strings.NewReplacer(pairs...)
}
