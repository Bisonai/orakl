package metrics

import (
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

func TestConfigInfo(t *testing.T) {
	SetConfigCategories(map[string]string{"KRW-USD": "fx", "BTC-USDT": "crypto", "OLD-USDT": ""})
	t.Cleanup(func() { SetConfigCategories(nil) })
	want := `
# HELP orakl_node_config_info Loaded config (1) with its category: crypto, fx, equity, or unknown when the config bundle sets none
# TYPE orakl_node_config_info gauge
orakl_node_config_info{category="crypto",name="BTC-USDT"} 1
orakl_node_config_info{category="fx",name="KRW-USD"} 1
orakl_node_config_info{category="unknown",name="OLD-USDT"} 1
`
	require.NoError(t, testutil.GatherAndCompare(prometheus.DefaultGatherer, strings.NewReader(want), "orakl_node_config_info"))

	// replaced as a whole on refresh
	SetConfigCategories(map[string]string{"BTC-USDT": "crypto"})
	n, err := testutil.GatherAndCount(prometheus.DefaultGatherer, "orakl_node_config_info")
	require.NoError(t, err)
	require.Equal(t, 1, n)
}
