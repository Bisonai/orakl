// Package configfetchtest serves orakl-config files to configfetch in tests of
// other packages. It configures a throwaway GitHub App and answers the GitHub
// API through http.DefaultTransport (used by the request package), so no
// production hook is needed and no request leaves the process.
package configfetchtest

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	apiHost        = "api.github.com"
	installationID = "1"
	contentsPrefix = "/repos/Bisonai/orakl-config/contents"
)

var (
	keyOnce sync.Once
	keyPEM  string
	keyErr  error
)

// testKey returns an RSA key PEM, generated once per process.
func testKey() (string, error) {
	keyOnce.Do(func() {
		var key *rsa.PrivateKey
		key, keyErr = rsa.GenerateKey(rand.Reader, 2048)
		if keyErr == nil {
			keyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
		}
	})
	return keyPEM, keyErr
}

// Serve makes configfetch read config files from h for the duration of t.
// h sees the config path (e.g. /mainnet_feeds.json) as r.URL.Path.
func Serve(t testing.TB, h http.Handler) {
	t.Helper()
	key, err := testKey()
	if err != nil {
		t.Fatalf("configfetchtest: %v", err)
	}
	for k, v := range env(key) {
		t.Setenv(k, v)
	}
	orig := http.DefaultTransport
	http.DefaultTransport = transport{next: orig, h: h}
	t.Cleanup(func() { http.DefaultTransport = orig })
}

// Install is Serve for TestMain: it sets the env and transport process-wide
// and returns a func that restores both.
func Install(h http.Handler) (restore func(), err error) {
	key, err := testKey()
	if err != nil {
		return nil, err
	}
	type prev struct {
		v  string
		ok bool
	}
	saved := map[string]prev{}
	restoreEnv := func() {
		for k, p := range saved {
			if p.ok {
				_ = os.Setenv(k, p.v)
			} else {
				_ = os.Unsetenv(k)
			}
		}
	}
	for k, v := range env(key) {
		old, ok := os.LookupEnv(k)
		saved[k] = prev{old, ok}
		if err := os.Setenv(k, v); err != nil {
			restoreEnv()
			return nil, err
		}
	}
	orig := http.DefaultTransport
	http.DefaultTransport = transport{next: orig, h: h}
	return func() {
		http.DefaultTransport = orig
		restoreEnv()
	}, nil
}

func env(key string) map[string]string {
	return map[string]string{
		"CONFIG_GITHUB_APP_CLIENT_ID":   "Iv1.configfetchtest",
		"CONFIG_GITHUB_INSTALLATION_ID": installationID,
		"CONFIG_GITHUB_APP_KEY":         key,
		"CONFIG_GITHUB_REF":             "",
	}
}

// transport answers GitHub API requests (token + contents) and passes every
// other request to next.
type transport struct {
	next http.RoundTripper
	h    http.Handler
}

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != apiHost {
		return t.next.RoundTrip(req)
	}
	rec := httptest.NewRecorder()
	switch {
	case req.Method == http.MethodPost && req.URL.Path == "/app/installations/"+installationID+"/access_tokens":
		rec.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(rec).Encode(map[string]any{"token": "configfetchtest", "expires_at": time.Now().Add(time.Hour)})
	case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, contentsPrefix+"/"):
		r := req.Clone(req.Context())
		r.URL.Path = strings.TrimPrefix(req.URL.Path, contentsPrefix)
		r.URL.RawPath = ""
		r.RequestURI = r.URL.RequestURI()
		if r.Body == nil {
			r.Body = http.NoBody
		}
		t.h.ServeHTTP(rec, r)
		if err := req.Context().Err(); err != nil {
			return nil, err // client timeout or cancel while h was running
		}
	default:
		rec.WriteHeader(http.StatusNotFound)
	}
	resp := rec.Result()
	// Recorder bodies are fully buffered; give the caller a fresh reader.
	b, _ := io.ReadAll(resp.Body)
	resp.Body = io.NopCloser(bytes.NewReader(b))
	resp.Request = req
	return resp, nil
}
