package rpcdial

import (
	"errors"
	"net/http"
	"net/url"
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
	// http.Client does this for a URL it knows
	if user := rt.endpoint.User; user != nil && out.Header.Get("Authorization") == "" {
		pass, _ := user.Password()
		out.SetBasicAuth(user.Username(), pass)
	}
	resp, err := rt.base.RoundTrip(out)
	if err != nil {
		return nil, err
	}
	resp.Request = req
	// Without Location http.Client returns a redirect as a plain non-2xx reply.
	// Its target may quote the key, and following is no use: 301-303 become a GET
	// without the JSON-RPC body, 307/308 are not followed without GetBody.
	// The rpc client puts the body in its error, and that often quotes the target too.
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Header.Del("Location")
		resp.Body.Close()
		resp.Body = http.NoBody
		resp.ContentLength = 0
	}
	return resp, nil
}
