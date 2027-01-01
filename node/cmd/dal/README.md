# DAL

API keys are stored in a SQLite file and usage is exposed as Prometheus metrics.

| Env               | Description                                                                                      |
| ----------------- | ------------------------------------------------------------------------------------------------ |
| `DAL_SQLITE_PATH` | Required. Path of the SQLite key file, e.g. `/app/data/dal.db`. Put it on a persistent volume. DAL refuses to start if the file does not exist; `keys add`/`keys import` create it. The directory must be writable (SQLite WAL files). |
| `CHAIN`           | Required. `kairos`, `mainnet` or `test`.                                                          |
| `REDIS_HOST`, `REDIS_PORT` | Redis used by the collector.                                                            |
| `DAL_HISTORY_ENABLED` | Price history for `GET /v2/feeds/history`; on by default, `false` turns it off. Also off when neither `DAL_HISTORY_PATH` nor `DAL_SQLITE_PATH` is set. If the file cannot be opened DAL runs without history, unless this is set to `true` (then it fails to start, also when no path is set). |
| `DAL_HISTORY_PATH` | SQLite file of the price history. Default `history.db` in the directory of `DAL_SQLITE_PATH`. |
| `DAL_HISTORY_INTERVAL` | Sampling window; the last value per symbol per window is kept. Default `5m`; must divide `1h`. |
| `DAL_HISTORY_RETENTION` | History older than this is deleted hourly. Default `168h`, at least `24h`; `range=7d` needs `168h`. |
| `DAL_WS_MAX_CONNECTIONS_PER_KEY` | Concurrent `/v2/ws` connections per API key; more are refused with 429 (`dal_websocket_rejected_total`). Default `10`, `0` = no limit. |

## API

`GET /v2/symbols`, `GET /v2/feeds`, `GET /v2/feeds/history` and `/v2/ws` (WebSocket), all with `X-API-Key`; design and message formats in [#3075](https://github.com/Bisonai/orakl/issues/3075). Errors are `{"error": {"code", "message"}}` on every path. `/v2/ws` requests are counted in `dal_websocket_requests_total{key,method,result}`. A reverse proxy in front of DAL must forward WebSocket upgrades for `/v2/ws`. `GET /`, `/version` and `/metrics` need no key.

## Price history

`GET /v2/feeds/history?symbols=BTC-USDT,ETH-USDT` (`symbols` optional, default all) returns the stored history. `range` is `24h` (default) or `7d`; `step` (default `DAL_HISTORY_INTERVAL`) is a multiple of the interval and keeps the last value per step. Unknown symbols are 404, invalid parameters 400; with history off, 503.

```json
{"data": {"BTC-USDT": {"decimals": 8, "points": [{"time": 1700000000000, "value": "9876543210000"}]}}}
```

`time` is the window (or step) start in unix ms, `value` the raw value. A window without updates has no point. After a decimals change only points at the current decimals are returned. A request may cover at most 100k points (symbols x range/step), so all symbols with `range=7d` need `step=1h`. Responses are cached in memory for 1 minute per symbols/range/step, and concurrent identical requests share one query, so new samples can show up to a minute late.

## API keys

Keys are managed with the `keys` subcommand of the DAL binary (`dalbin` in the image, `go run ./cmd/dal` locally), against the file at `DAL_SQLITE_PATH`:

```sh
dalbin keys list                       # key<TAB>description
dalbin keys add <key> <description>    # add, or update description
dalbin keys remove <key>
dalbin keys import keys.csv            # "key,description" rows, no header; "-" reads stdin
```

`keys add` takes the key as an argument, so it lands in shell history. To avoid that, read the key silently and pipe it:

```sh
read -rs -p 'API key: ' k; echo
printf '%s,%s\n' "$k" "<description>" | dalbin keys import -
unset k
```

The description is used as the `key` label of the metrics, so give every key a short, unique one. A new key works immediately, unless a client already tried it while it was missing: rejected keys are remembered for 30 s. A removed key, or a changed description, can take up to 1 hour (key cache TTL) to apply to new requests and new WebSocket connections. Established WebSocket connections are only checked at connect time and are not dropped when their key is removed; restart DAL to apply at once and drop them.

`keys import` only adds or updates keys; it never deletes keys missing from the CSV.

The file can also be edited with `sqlite3` (`keys(key TEXT UNIQUE, description TEXT)`).

## Metrics

Served at `GET /metrics` on the API port (8090). `key` is the key description, `unknown` for a missing or invalid key, `unnamed` for a key with an empty description. `endpoint` is the route (e.g. `/v2/feeds`), `other` for unmatched paths. Descriptions equal to a reserved label (`unknown`, `error`, `unnamed`) or starting with `key_` are exported as `key_<description>`, so distinct descriptions never share a label. A key-store failure returns 503 (`key="error"`). `dal_websocket_subscriptions_total` counts new subscriptions to known symbols (repeats not counted).

`/metrics` needs no API key and exposes key descriptions with their traffic; do not expose it publicly.

- `dal_rest_requests_total{key, endpoint, status}`
- `dal_rest_request_duration_seconds{endpoint, status}` (histogram, until the response is written)
- `dal_websocket_connections_total{key}`
- `dal_websocket_active_connections{key}`
- `dal_websocket_subscriptions_total{key}` (valid symbols only)
- `dal_websocket_rejected_total{key}` (429, connection limit per key)
- `dal_websocket_handshake_failures_total{reason}` (`unauthorized` = 401, `key_store_error` = 503)

## DAL stream (SSE)

`dal-stream` (`cmd/dal_stream`, image `orakl-dal-stream`) pushes DAL prices to browsers over Server-Sent Events without exposing a DAL API key. It runs as its own process, keeps one WebSocket to DAL subscribed to every symbol from `GET /v2/symbols` (re-fetched periodically), and once per tick sends each client only the requested symbols whose **value** changed. A new `aggregateTime` alone is not a change.

`GET /stream?symbols=BTC-USDT,ETH-USDT` (`symbols` optional, default all; unknown symbols are 400) answers `text/event-stream`:

```
retry: 3000

event: snapshot
data: {"t":1763856000000,"d":{"BTC-USDT":["61410.18",1763855999600],"ETH-USDT":["2500",1763855999700]}}

event: update
data: {"t":1763856001000,"d":{"BTC-USDT":["61411.02",1763856000800]}}

: ping
```

`t` is the tick (or connect) time in unix ms. `d` maps symbol to `[price, aggregateTime ms]`; the price is a decimal string already scaled by `decimals` (no trailing zeros). `snapshot` comes once on connect with the value of every requested symbol as of the last tick (symbols without data yet are left out); `update` comes at most once per tick and only when a requested symbol changed. `: ping` comments keep idle streams open. Slow clients are dropped (bounded queue), not buffered. Only `GET` and `OPTIONS` are allowed. A request with an `Origin` not in `DAL_STREAM_ALLOWED_ORIGINS` is 403; listed origins get `Access-Control-Allow-Origin`. The connection limits answer 503 (total) and 429 (per client IP; IPv6 clients are counted per /64). A browser `EventSource` does not reconnect after a non-200 answer (400, 403, 429, 503, e.g. while dal-stream starts), so clients should recreate it on `error` when `readyState` is `CLOSED`, with backoff.

`GET /health` is 200 only while the upstream is connected and sent data within `DAL_STREAM_STALE_AFTER`, else 503. Metrics (`GET /metrics`) and `GET /version` are on a separate listener: `dal_stream_active_connections`, `dal_stream_connections_total`, `dal_stream_rejected_connections_total{reason}`, `dal_stream_slow_client_drops_total`, `dal_stream_bytes_sent_total`, `dal_stream_upstream_connected`, `dal_stream_upstream_reconnects_total`, `dal_stream_upstream_last_message_age_seconds`, `dal_stream_changed_symbols_per_tick`.

| Env | Description |
| --- | --- |
| `DAL_URL` | Required. DAL base URL, `http(s)://host:port`. dal-stream uses DAL API v2: `GET <DAL_URL>/v2/symbols` and the WebSocket `<DAL_URL>/v2/ws` (DAL ≥ v0.0.37). |
| `DAL_API_KEY` | Required. DAL API key (`X-API-Key`). |
| `DAL_STREAM_ADDR` | Public listen address (`/stream`, `/health`). Default `:8080`. |
| `DAL_STREAM_METRICS_ADDR` | Listen address of `/metrics` and `/version`. Default `:8081`; do not expose publicly. |
| `DAL_STREAM_TICK` | Update interval. Default `1s`. |
| `DAL_STREAM_MAX_CONNECTIONS` | Max open streams. Default `1000`. |
| `DAL_STREAM_MAX_CONNECTIONS_PER_IP` | Max open streams per client IP. Default `10`. |
| `DAL_STREAM_TRUSTED_PROXIES` | Comma-separated IPs/CIDRs of reverse proxies. `X-Forwarded-For` is used for the client IP only when the direct peer is listed (rightmost untrusted hop wins). Default none. |
| `DAL_STREAM_ALLOWED_ORIGINS` | Comma-separated exact browser origins, e.g. `https://orakl.network`. Default none (browser requests with an `Origin` are rejected). |
| `DAL_STREAM_SYMBOLS_REFRESH` | How often `GET /v2/symbols` is re-fetched to pick up DAL config reloads. Default `5m`. |
| `DAL_STREAM_STALE_AFTER` | No DAL message for this long fails `/health` and reconnects the upstream. Default `10s`. |
