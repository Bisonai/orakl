package dal

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	errorsentinel "bisonai.com/orakl/node/pkg/error"
	"bisonai.com/orakl/node/pkg/utils/configfetch/configfetchtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Retry behaviour is covered in pkg/utils/configfetch; these
// tests only check the DAL wrapper (path + decoding + error propagation).

const validConfigsBody = `[{"id":1,"name":"BTC-USDT","fetchInterval":2000,"aggregateInterval":5000,"submitInterval":15000}]`

// withFetchServer serves configfetch requests from handler.
func withFetchServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	configfetchtest.Serve(t, handler)
}

func TestFetchConfigsDecodesBundle(t *testing.T) {
	withFetchServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/mainnet_feeds.json", r.URL.Path)
		_, _ = w.Write([]byte(validConfigsBody))
	})

	configs, err := fetchConfigs(context.Background(), "mainnet")
	require.NoError(t, err)
	require.Len(t, configs, 1)
	assert.Equal(t, "BTC-USDT", configs[0].Name)
}

func TestFetchConfigsNoRetryOn404(t *testing.T) {
	var calls atomic.Int32
	withFetchServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
	})

	_, err := fetchConfigs(context.Background(), "mainnet")
	require.Error(t, err)
	assert.True(t, errors.Is(err, errorsentinel.ErrRequestStatusNotOk))
	assert.Contains(t, err.Error(), "status 404")
	assert.Equal(t, int32(1), calls.Load())
}

func TestFetchConfigsRejectsInvalidBundle(t *testing.T) {
	for _, body := range []string{
		`[]`, `null`, `[{}]`,
		`[{"name":"BTC-USDT"},{"name":""}]`,
		`[{"name":"BTC-USDT"},{"name":"ETH-USDT"},{"name":"BTC-USDT"}]`,
		`[{"name":"BTC-USDT"},{"name":"BTC-USDT","offchain":true}]`,
	} {
		t.Run(body, func(t *testing.T) {
			withFetchServer(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			})

			configs, err := fetchConfigs(context.Background(), "mainnet")
			require.ErrorIs(t, err, errorsentinel.ErrInvalidConfigBundle)
			assert.Contains(t, err.Error(), "mainnet_feeds.json")
			assert.Nil(t, configs)
		})
	}
}

func TestFetchConfigsDropsOffchain(t *testing.T) {
	withFetchServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"name":"BTC-USDT"},{"name":"PHP-USD","offchain":true}]`))
	})

	configs, err := fetchConfigs(context.Background(), "mainnet")
	require.NoError(t, err)
	require.Len(t, configs, 1)
	assert.Equal(t, "BTC-USDT", configs[0].Name)
}

func TestFetchConfigsRejectsAllOffchain(t *testing.T) {
	withFetchServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"name":"PHP-USD","offchain":true}]`))
	})

	_, err := fetchConfigs(context.Background(), "mainnet")
	assert.ErrorIs(t, err, errorsentinel.ErrDalEmptyConfigs)
}

func TestApplyConfigsRefusesAllOffchain(t *testing.T) {
	// refused before the collector or hub is touched
	err := ApplyConfigs(context.Background(), nil, nil, []Config{{Name: "PHP-USD", Offchain: true}})
	assert.ErrorIs(t, err, errorsentinel.ErrDalEmptyConfigs)
}
