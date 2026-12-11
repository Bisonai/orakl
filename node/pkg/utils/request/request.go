package request

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	errorSentinel "bisonai.com/orakl/node/pkg/error"
	"github.com/rs/zerolog/log"
)

const DefaultTimeout = 2 * time.Second

const (
	// idle connections kept per proxy; all target hosts share the proxy's
	// connections (plain HTTP to the proxy)
	proxyMaxIdleConns = 64
	// below nginx's default keepalive_timeout (75s), so an idle connection is
	// not reused just as the proxy closes it
	proxyIdleConnTimeout = 50 * time.Second
	// at most this much of a non-200 body is read so the connection can be reused
	maxDrainBytes = 64 << 10
)

// proxyTransports holds one transport per proxy URL, so requests through a
// proxy reuse its connections instead of opening (and leaving open) a new one
// each time.
var proxyTransports sync.Map // proxy URL -> *http.Transport

type RequestConfig struct {
	Context  context.Context
	Timeout  time.Duration
	Endpoint string
	Body     interface{}
	Headers  map[string]string
	Proxy    string
	Method   string
}

type RequestOption func(*RequestConfig)

func WithTimeout(timeout time.Duration) RequestOption {
	return func(config *RequestConfig) {
		config.Timeout = timeout
	}
}

func WithContext(ctx context.Context) RequestOption {
	return func(config *RequestConfig) {
		config.Context = ctx
	}
}

func WithEndpoint(endpoint string) RequestOption {
	return func(config *RequestConfig) {
		config.Endpoint = endpoint
	}
}

func WithBody(body interface{}) RequestOption {
	return func(config *RequestConfig) {
		config.Body = body
	}
}

func WithHeaders(headers map[string]string) RequestOption {
	return func(config *RequestConfig) {
		config.Headers = headers
	}
}

func WithProxy(proxy string) RequestOption {
	return func(config *RequestConfig) {
		config.Proxy = proxy
	}
}

func WithMethod(method string) RequestOption {
	return func(config *RequestConfig) {
		config.Method = method
	}
}

// StatusError is a non-200 response. errors.Is(err, ErrRequestStatusNotOk)
// holds for it, as before it carried the code.
type StatusError struct {
	Code int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s: status %d", errorSentinel.ErrRequestStatusNotOk.Error(), e.Code)
}

func (e *StatusError) Unwrap() error {
	return errorSentinel.ErrRequestStatusNotOk
}

func Request[T any](opts ...RequestOption) (T, error) {
	var result T

	config := RequestConfig{
		Timeout: DefaultTimeout,
		Method:  "GET",
	}
	for _, opt := range opts {
		opt(&config)
	}
	response, err := requestRaw(config)
	if err != nil {
		log.Error().Err(err).Msg("failed to make request")
		return result, err
	}
	// closing the body returns the connection to the pool
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		log.Info().
			Int("status", response.StatusCode).
			Str("url", config.Endpoint).
			Msg("failed to make request")
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, maxDrainBytes))
		return result, &StatusError{Code: response.StatusCode}
	}

	resultBody, err := io.ReadAll(response.Body)
	if err != nil {
		log.Error().Err(err).Msg("failed to read response body")

		return result, err
	}

	err = json.Unmarshal(resultBody, &result)
	if err != nil {
		log.Error().Err(err).Str("resultBody", string(resultBody)).Msg("failed to unmarshal response body")
		return result, err
	}

	return result, nil
}

func RequestRaw(opts ...RequestOption) (*http.Response, error) {
	config := RequestConfig{
		Timeout: DefaultTimeout,
		Method:  "GET",
	}
	for _, opt := range opts {
		opt(&config)
	}
	return requestRaw(config)
}

func requestRaw(config RequestConfig) (*http.Response, error) {
	var body io.Reader

	if config.Body != nil {
		marshalledData, err := json.Marshal(config.Body)
		if err != nil {
			log.Error().Err(err).Msg("failed to marshal request body")
			return nil, err
		}
		body = bytes.NewReader(marshalledData)
	}

	url, err := url.Parse(config.Endpoint)
	if err != nil {
		log.Error().Err(err).Str("url", config.Endpoint).Msg("failed to parse url")
		return nil, err
	}

	validMethods := map[string]bool{"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true}
	if !validMethods[config.Method] {
		log.Error().Str("method", config.Method).Msg("invalid method")
		return nil, errorSentinel.ErrRequestInvalidMethod
	}

	ctx := config.Context
	if ctx == nil {
		ctx = context.Background()
	}

	req, err := http.NewRequestWithContext(
		ctx,
		config.Method,
		url.String(),
		body,
	)
	if err != nil {
		log.Error().Err(err).Msg("failed to create request")
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	if len(config.Headers) > 0 {
		for key, value := range config.Headers {
			req.Header.Set(key, value)
		}
	}

	client := &http.Client{
		Timeout: config.Timeout,
	}

	if config.Proxy != "" {
		transport, err := proxyTransport(config.Proxy)
		if err != nil {
			return nil, err
		}
		client.Transport = transport

		if url.Scheme == "https" {
			url.Scheme = "http"
			req.URL = url
		}
	}

	return client.Do(req)
}

// proxyTransport returns the shared transport for proxyURL.
func proxyTransport(proxyURL string) (*http.Transport, error) {
	if t, ok := proxyTransports.Load(proxyURL); ok {
		return t.(*http.Transport), nil
	}
	parsedURL, err := url.Parse(proxyURL)
	if err != nil {
		log.Error().Err(err).Str("proxy", proxyURL).Msg("failed to parse proxy")
		return nil, err
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = http.ProxyURL(parsedURL)
	t.MaxIdleConns = proxyMaxIdleConns
	t.MaxIdleConnsPerHost = proxyMaxIdleConns
	t.IdleConnTimeout = proxyIdleConnTimeout
	actual, _ := proxyTransports.LoadOrStore(proxyURL, t)
	return actual.(*http.Transport), nil
}
