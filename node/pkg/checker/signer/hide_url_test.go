package signer

import (
	"bytes"
	"context"
	"testing"

	"bisonai.com/orakl/node/pkg/utils/loginit"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Neither the returned error nor the log line, written as the sentinel does,
// may hold the path or query of the RPC URL.
func TestRPCErrorHidesURL(t *testing.T) {
	const fakeKey = "fake-api-key"
	const rpcURL = "http://127.0.0.1:1/v1/" + fakeKey + "?auth=" + fakeKey

	marshal, level, logger := zerolog.ErrorMarshalFunc, zerolog.GlobalLevel(), log.Logger
	t.Cleanup(func() {
		zerolog.ErrorMarshalFunc = marshal
		zerolog.SetGlobalLevel(level)
		log.Logger = logger
	})
	var buf bytes.Buffer
	log.Logger = zerolog.New(&buf)
	loginit.InitZeroLog()

	_, err := GetSignerAddresses(context.Background(), rpcURL, "0x0")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), fakeKey)

	_, err = ExtractExpirationFromContract(context.Background(), rpcURL, "0x0", "0x0")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), fakeKey)

	assert.Contains(t, buf.String(), "Failed to read contract")
	assert.Contains(t, buf.String(), "http://127.0.0.1:1")
	assert.NotContains(t, buf.String(), fakeKey)
}
