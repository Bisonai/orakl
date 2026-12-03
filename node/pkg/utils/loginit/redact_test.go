package loginit

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
)

const fakeKey = "0123456789abcdef0123456789abcdef01234567"

func TestRedactURLs(t *testing.T) {
	for in, want := range map[string]string{
		`Post "https://rpc.example/v1/rpc/` + fakeKey + `": http2: GOAWAY`: `Post "https://rpc.example/v1/rpc/***": http2: GOAWAY`,
		`dial wss://rpc.example/ws/` + fakeKey + `: EOF`:                   `dial wss://rpc.example/ws/***: EOF`,
		`https://u:p@host/x`:                              `https://***@host/x`,
		`redis://:pass@host:6379/0`:                       `redis://***@host:6379/0`,
		`https://h/x?symbol=BTC&api_key=abc&t=1`:          `https://h/x?symbol=BTC&api_key=***&t=1`,
		`get https://h/v2/feeds/history?symbols=BTC-USDT`: `get https://h/v2/feeds/history?symbols=BTC-USDT`,
		// ordinary long words and contract addresses stay readable
		`https://h/some-very-long-endpoint-name/x`:                     `https://h/some-very-long-endpoint-name/x`,
		`https://h/a/0x1234567890123456789012345678901234567890`:       `https://h/a/0x1234567890123456789012345678901234567890`,
		`no url here ` + fakeKey:                                       `no url here ` + fakeKey,
		`a https://h/` + fakeKey + ` and b https://h/` + fakeKey + `.`: `a https://h/*** and b https://h/***.`,
		`https://h:bad%port/` + fakeKey:                                `https://***`,
	} {
		assert.Equal(t, want, RedactURLs(in))
	}
}

type nilErr struct{}

func (e *nilErr) Error() string { panic("called on nil") }

func TestErrorFieldRedacted(t *testing.T) {
	orig := zerolog.ErrorMarshalFunc
	t.Cleanup(func() { zerolog.ErrorMarshalFunc = orig })
	zerolog.ErrorMarshalFunc = redactError

	log := func(err error) string {
		var buf bytes.Buffer
		l := zerolog.New(&buf)
		l.Error().Err(err).Msg("m")
		return buf.String()
	}
	uerr := &url.Error{Op: "Post", URL: "https://rpc.example/v1/rpc/" + fakeKey, Err: errors.New("EOF")}
	for _, err := range []error{uerr, fmt.Errorf("wrapped: %w", uerr), errors.Join(uerr, uerr)} {
		out := log(err)
		assert.NotContains(t, out, fakeKey)
		assert.Contains(t, out, "rpc.example/v1/rpc/***")
	}
	assert.Contains(t, log(errors.New("plain")), `"error":"plain"`)
	assert.False(t, strings.Contains(log(nil), `"error":`))
	assert.NotPanics(t, func() { log((*nilErr)(nil)) })
}
