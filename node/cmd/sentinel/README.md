# Sentinel

Monitors the Orakl services. Checkers (`pkg/checker`) run regularly and export Prometheus metrics at `GET /metrics`; alerts are built on those.

## Settings

See [`.env.sentinel.example`](../../.env.sentinel.example). `BALANCE_WALLETS` is also required: comma-separated `<address>:<minimum KAIA>[:<role>]`.

## Checkers

A checker that panics or stops with an error is restarted with backoff (5 s to 1 min) while the others keep running; `orakl_sentinel_checker_failures_total{checker,reason}` (reason `panic` / `error`) counts it, so alert on its increase. Only a missing required setting, or a malformed `JSON_RPC_URL`, `BALANCE_WALLETS`, `CHAIN` or `PROXIES`, exits the process at startup; an unreachable RPC is retried. An invalid or non-positive check interval falls back to its default with a warning. `SIGHUP` reloads the feed config of the DAL and onchain checkers.

### Health Checker

Calls health check URLs regularly and exports whether each service is alive.

The URLs per chain are in the JSON files in `pkg/checker/health`.

### Balance Checker

Reads the wallets in `BALANCE_WALLETS` regularly and exports their balance and minimum.

### DAL Checker

Checks DAL service status over DAL API v2: REST freshness (`/v2/feeds`) and WebSocket pushes (`/v2/ws`). Every `orakl_dal_check_*` metric carries `api="v2"`; only `update` events count as pushes (snapshots never refresh a stale symbol). Endpoint overrides: [`.env.sentinel.example`](../../.env.sentinel.example).

### Peers Checker

Check orakl node cluster peer counts

### Signer Checker

Check signer expirations from contracts
