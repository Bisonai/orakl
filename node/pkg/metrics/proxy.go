package metrics

import (
	metricnames "bisonai.com/orakl/node/pkg/metrics/names"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	proxyFailovers = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: metricnames.ProxyFailovers,
		Help: "Times a proxy pool (ws/<provider> or http/<host>) moved to its next proxy after a failure",
	}, []string{metricnames.PoolLabel})
	proxyCurrent = promauto.NewGaugeVec(prometheus.GaugeOpts{
		Name: metricnames.ProxyCurrent,
		Help: "1 for the proxy a pool (ws/<provider> or http/<host>) currently uses",
	}, []string{metricnames.PoolLabel, metricnames.ProxyLabel})
)

// ProxyFailover counts one failover of pool.
func ProxyFailover(pool string) {
	proxyFailovers.WithLabelValues(pool).Inc()
}

// SetProxyCurrent moves pool's current-proxy series from old to new ("" =
// none).
func SetProxyCurrent(pool, old, new string) {
	if old != "" {
		proxyCurrent.DeleteLabelValues(pool, old)
	}
	if new != "" {
		proxyCurrent.WithLabelValues(pool, new).Set(1)
	}
}
