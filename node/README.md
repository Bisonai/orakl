# Orakl Node

**Orakl Node for Offchain Aggregation**

## Table of Contents

- [Introduction](#introduction)
- [Project Structure](#project-structure)
- [Packages](#packages)
  - [Main Elements](#main-elements)
- [Quickstart](#quickstart)
  - [Prerequisites](#prerequisites)
  - [Setup `.env`](#setup-env)
  - [Database Initialization](#database-initialization)
  - [Optional Setups](#optional-setups)
  - [Run Node](#run-node)
- [Admin API auth](#admin-api-auth)
- [Node state (SQLite)](#node-state-sqlite)
- [Admin CLI](#admin-cli)
- [DAL](#dal)
  - [API keys](#api-keys)
  - [Metrics](#metrics)
  - [Migrating keys from PostgreSQL](#migrating-keys-from-postgresql)
  - [DAL stream (SSE)](#dal-stream-sse)
- [Running tests](#running-tests)
- [Other Task Commands](#other-task-commands)
  - [Unit Test](#unit-test)
  - [Commands](#commands)
  - [Scripts](#scripts)
  - [CLI](#cli)
- [Troubleshooting](#troubleshooting)
  - [`Kaia` package compile error](#kaia-package-compile-error)

## Introduction

Offchain aggregator performs the following steps to regularly submit data into the chain:

1. Fetch price data and save it into the database.
2. Send and receive data with other nodes, aggregate all received data, and save aggregated data into the database.
3. Submit aggregated data into the chain.

<figure><img src="./Node.drawio.svg" alt=""><figcaption><p>Set of `Admin`, `fetcher`, `aggregator`, and `reporter` runs in a single Orakl Node</p></figcaption></figure>

<figure><img src="./DAL.drawio.svg" alt=""><figcaption><p>Data Availability Layer</p></figcaption></figure>

## Project Structure

Modular Monolithic with loose coupling between packages:

- `cmd`: Holds entry points to run basic functionalities.
- `migrations`: Migration files to initialize PostgreSQL tables.
- `pkg`: Implementation packages for offchain aggregator.
- `script`: Scripts for testing purposes, such as smoke tests or temporary usage.
- `taskfiles`: Taskfile holding commands to run the application.

## Packages

Check the source code inside `./pkg` for details:

- **Boot**: Handles peer initial connection. One Boot API should be running for node meshes.
- **Admin**: Provides an API for the user interface, performing CRUD operations for system tables and controlling other packages through bus messages (e.g., stopping fetcher).
- **Aggregator**: Shares recently fetched data with other aggregators and saves it as `global_aggregate`.
- **Bus**: Facilitates message bus communication among multiple packages.
- **DB**: Offers helper functions for querying PostgreSQL or Redis databases.
- **Fetcher**: Regularly retrieves data from the data source and stores it in the database.
- **Libp2p**: Assists in utilizing the libp2p package at a higher level.
- **Raft**: Implements simple raft consensus for leader election and syncing among multiple peers.
- **Reporter**: Submits data from `global_aggregates` with the latest Round to the chain.
- **Utils**: Contains helper functions usable among other packages.
- **wss**: Helper package for websocket implementation
- **websocketfetcher**: Fetcher app based on websocket
- **dal**: Data Availability Layer API

### Main Elements

- **Admin API**: Supports an interface to add entries to the table or control internal applications.
- **Fetcher**: Continuously retrieves data from the data source for entries declared in the adapters table.
- **Aggregator**: Sends and receives locally fetched data to/from other offchain aggregators, storing it in the `global_aggregates` table.
- **Reporter**: Submits all data from `global_aggregates` with the most recent round.

## Quickstart

### Prerequisites

Ensure you have the following installed and set up:

- Go: [Installation Guide](https://go.dev/doc/install)
- golang-migrate: [Installation Guide](https://github.com/golang-migrate/migrate/releases)
- go-taskfile: [Installation Guide](https://taskfile.dev/installation/)
- PostgreSQL: [Installation Guide](https://www.postgresql.org/download/)
- Redis: [Installation Guide](https://redis.io/docs/install/install-redis/install-redis-on-linux/)

### Setup `.env`

```sh
# Application port for the admin API, defaults to 8088
APP_PORT=<Your App Port>

# Optional metrics-only port (node); serves just GET /metrics (same as /api/v1/metrics), no auth, must differ from APP_PORT. Unset = disabled
METRICS_PORT=<Your Metrics Port>

# Optional admin API bearer token (env); when set, state-changing admin requests (not GET/HEAD/OPTIONS) need `Authorization: Bearer <token>`. Unset = no auth. See [Admin API auth](#admin-api-auth)
ADMIN_TOKEN=<Your Admin Token>

# PostgreSQL connection URL
DATABASE_URL=<Your Database URL>

# Redis host, defaults to localhost
REDIS_HOST=<Your Redis Host>

# Redis port, defaults to 6379
REDIS_PORT=<Your Redis Port>

# provider URL for `kaia_helper`
KAIA_PROVIDER_URL=<Your Provider URL>

# provider URL for `eth_helper`
ETH_PROVIDER_URL=<Provider URL>

# Contract for submission
SUBMISSION_PROXY_CONTRACT=<Your Submission Proxy Contract>

# Delegator URL, tx fee is directly paid from reporter if not provided
DELEGATOR_URL=<Your Delegator URL>

# Signer PK generates a signature value for submission based on this value. EOA address should be whitelisted in the SubmissionProxy contract to be used.
SIGNER_PK=<Your Signer PK>

# Encrypt Password, this is referenced to store encrypted wallet pk into table. defaults to 'anything'
ENCRYPT_PASSWORD=<Your Encrypt Password>

# Chain name, 'kairos', 'mainnet', or 'test'
CHAIN=<Your Chain Name>

# orakl-config is read through the GitHub API with a GitHub App token; all three are required. Optional CONFIG_GITHUB_REF defaults to master
CONFIG_GITHUB_APP_CLIENT_ID=<Your GitHub App Client ID>
CONFIG_GITHUB_INSTALLATION_ID=<Your GitHub App Installation ID>
CONFIG_GITHUB_APP_KEY='-----BEGIN RSA PRIVATE KEY-----\n...'
# CONFIG_GITHUB_REF=
# Optional reporter/DAL feed config reload interval (Go duration), defaults to 5m; 0 disables polling. SIGHUP also reloads. Only changes are applied; empty bundles or a >50% pair drop are refused (restart to apply)
# CONFIG_RELOAD_INTERVAL=

# tx submission wallet for `kaia_helper`
KAIA_REPORTER_PK=<Your Reporter PK>

# tx submission wallet for `eth_helper`
ETH_REPORTER_PK=<Reporter PK>

# Required for secure connection
PRIVATE_NETWORK_SECRET=<Your Private Network Secret>

# Port for Boot API, defaults to 8089
BOOT_API_PORT=<Your Boot API Port>

# Boot API connection URL
BOOT_API_URL=<Your Boot API URL>

# Boot API SQLite peer file, required by the Boot API (not by nodes)
BOOT_SQLITE_PATH=<Path, e.g. ./boot.db>

# Node SQLite state file, only used by `nodebin state` (not at runtime yet)
NODE_SQLITE_PATH=<Path, e.g. ./node.db>

# Pinger priviliged set, not required from built image
WITHOUT_PING_PRIVILEGED=<Set true if running local>

# provider URLs referenced from fetcher, uses public JSON-RPC if not provided
FETCHER_CYPRESS_PROVIDER_URL=<Your Cypress provider URL>
FETCHER_ETHEREUM_PROVIDER_URL=<Your Ethereum provider URL>
```

### Database Initialization

After go-migrate is installed, run migration with the following command:
More details about go migrate cli command can be found [here](https://github.com/golang-migrate/migrate/tree/master/cmd/migrate)

```sh
# node
migrate -database "{$DATABASE_URL}" -path ./migrations/node up
```

This process will generate required tables and constraints to run the service.

### Optional Setups

Following are optional setups which helps the application run more smoothly.

1. Proxies

Proxies are referenced from fetcher to prevent being blocked from 3rd party data providers. If provided, fetcher will utilize proxy requests. Node: set `PROXIES` (see [Node state](#node-state-sqlite)).

2. Wallets

Wallets are referenced from reporter. If provided, each wallet will take a turn for submissions.

3. JSON-RPCs

JSON-RPCs are referenced from both fetcher and reporter. If provided, it'll try to use provided JSON-RPCs as a fallback in case of JSON-RPC failure.

---

If you want to set these settings, use [cli commands](#cli) while admin API is running. Admin API is run together while the node is running, or you can run Admin API separately without running the whole service through the following task command

```sh
task local:admin
```

- Run CLI commands while the admin API is running (e.g., `task local:add-wallet PK=0x123`).
- If the whole service was running when adding the settings, refresh the related service to apply changes (e.g., `task local:refresh-reporter`).

### Run Node

Follow these steps to set up and run the application:

1. **Set up the database**: Ensure Redis is running and create the node state file (`NODE_SQLITE_PATH=./node.db go run ./cmd/node state init`). The node itself does not use PostgreSQL.
2. **Copy .env.local to .env**: Copy the local environment settings to the main environment file

```sh
cp .env.local .env
```

3. **Update environment variables**: Replace `NODE_SQLITE_PATH`, `KAIA_REPORTER_PK`, `SIGNER_PK`, and other values with valid ones in the .env file.
4. **Run Boot API**:
   skip this step if connecting to pre-existing boot api

   ```sh
   task local:boot-api
   ```

5. **Run Node**: Execute this from a different shell.

   ```sh
   task local:node
   ```

## Admin API auth

Set `ADMIN_TOKEN` (env) to require `Authorization: Bearer <ADMIN_TOKEN>` on every state-changing admin request (any method other than `GET`/`HEAD`/`OPTIONS`, incl. unknown paths); missing or wrong token → `401`. Unset = no auth (opt-in per deployment; startup logs a warning). Surrounding whitespace is ignored. The token is compared in constant time and never logged. There is no rate limit on failed attempts, so use a high-entropy token, e.g. `openssl rand -hex 32`. Read-only `GET`s stay open so k8s probes, Prometheus scraping and sentinel (peercount, metrics) need no token; they expose no secrets. The separate `METRICS_PORT` listener is never authenticated.

Set `ADMIN_AUTH_REQUIRED=true` to make the token mandatory: if the resolved `ADMIN_TOKEN` is empty (unset or blank), the admin server refuses to start and `nodebin` exits non-zero at startup (before joining the network) instead of running unauthenticated. Read from env only.

| `ADMIN_AUTH_REQUIRED` ([`strconv.ParseBool`](https://pkg.go.dev/strconv#ParseBool)) | `ADMIN_TOKEN` set | `ADMIN_TOKEN` empty                |
| ---------------------------------------------- | ----------------- | ---------------------------------- |
| unset, `false`, `0` (also `f`, `F`, `FALSE`, `False`) | auth on           | no auth, startup warning (default) |
| `true`, `1` (also `t`, `T`, `TRUE`, `True`)    | auth on           | admin server fails to start        |
| anything else (e.g. `yes`, `on`)               | fails to start    | fails to start                     |

| Route (`/api/v1`)                                             | Auth when `ADMIN_TOKEN` set |
| ------------------------------------------------------------- | --------------------------- |
| `POST /fetcher/{start,stop,refresh}`                          | token                       |
| `POST /aggregator/{start,stop,refresh}`                       | token                       |
| `POST /aggregator/activate/:id`, `/aggregator/deactivate/:id` | token                       |
| `POST /aggregator/renew-signer`                               | token                       |
| `POST /config/sync`                                           | token                       |
| `POST /host/sync`                                             | token                       |
| any other non-`GET`/`HEAD` request                            | token                       |
| `GET /` (liveness/readiness)                                  | open                        |
| `GET /metrics`                                                | open                        |
| `GET /host/peercount`                                         | open                        |
| `GET /aggregator/signer` (public address + status)            | open                        |
| `GET /config` (config list)                                   | open                        |

```sh
curl -X POST -H "Authorization: Bearer $ADMIN_TOKEN" "http://localhost:$APP_PORT/api/v1/config/sync"
```

The `task local:*` commands that POST (`sync`, `refresh-fetcher`, `refresh-aggregator`, `renew-signer`, `sync-libp2p`) send the header from `.env`.

Browser requests are blocked regardless of `ADMIN_TOKEN` (#2725): there is no CORS middleware (no `Access-Control-Allow-*` headers, so preflights fail and pages cannot read responses), and any non-`GET`/`HEAD`/`OPTIONS` request carrying an `Origin` header or a `Sec-Fetch-Site` other than `none` gets `403`. Browsers send these on such requests, incl. `no-cors` simple POSTs that skip preflight; curl, Go clients and `nodebin admin` don't, so call the admin API from those, not from a web page or through a proxy that adds `Origin`. Read-only `GET`s are not covered. Still set `ADMIN_TOKEN` wherever `APP_PORT` is reachable by others.

## Node state (SQLite)

The node does not use PostgreSQL (#2695). Its only state, the signer keyring (incl. rotation) and the latest round per config, lives in a SQLite file. Configs and feeds are held in memory, loaded from orakl-config at boot and on `POST /api/v1/config/sync` (applied by `/fetcher/update` and `/aggregator/update`, which restart only what changed, or by `/fetcher/refresh` and `/aggregator/refresh`, which restart every pair). Config IDs (`GET /api/v1/config`, used by `/aggregator/activate/:id`) are process-local.

| Env                | Description |
| ------------------ | ----------- |
| `NODE_SQLITE_PATH` | Required. Path of the SQLite state file, e.g. `/app/data/node.db`. Put it on a persistent volume. `nodebin` refuses to start if it is unset or the file is missing (create it with `state init`). The directory must be writable (SQLite WAL files). |
| `PROXIES`  | Optional. Forward proxies for HTTP fetches **and** websockets, comma separated `http://host:port` (`ws://` = same), e.g. `http://172.0.200.20:4000,http://172.0.200.42:4000`. Each exchange websocket (`ws/<provider>`) and each REST host (`http/<host>`) sticks to one proxy, i.e. one source IP, chosen by hash of the key (same spread after restarts), and fails over to the next proxy when it stops working: websocket dial / handshake errors (e.g. 403 = IP blocked), REST transport errors or 403 / 407 / 429 / 5xx (not 404). No fail-back; a restart restores the spread. A provider's REST side calls use its websocket's current proxy. Metrics: `orakl_node_proxy_current{pool,proxy}`, `orakl_node_proxy_failovers_total{pool}`. List several proxies with different egress IPs for this to help. Covers every exchange / data-source call: feed REST, websockets, websocket providers' REST side calls (volume, kucoin token; test `TestProvidersRequestsUseProxy`) and the sentinel's Binance price check. Not: chain RPC (incl. DEX on-chain reads), DAL, delegator, boot API, GitHub config. Unset = connect directly. The removed `FETCHER_PROXIES` / `WS_PROXY` are rejected at startup. |
| `ENCRYPT_PASSWORD` | Same value as the node. Keyring private keys are encrypted with it. |

Rounds are persisted on every round advance (leader and follower) by an async writer, and flushed on SIGTERM/SIGINT; a restarted node continues after the stored round.

Use the `state` subcommand of the node binary (`nodebin` in the image, `go run ./cmd/node` locally):

```sh
nodebin state init            # empty store for a fresh node (keyring seeded from SIGNER_PK on first start)
nodebin state list            # address<TAB>state<TAB>tx_hash<TAB>updated_at, then config<TAB>round; never prints keys
```

`nodebin state import` is deprecated and refused; the SQLite file is the source of truth. Use `state init` for a fresh node.

## Admin CLI

`nodebin admin <command>` calls the admin API of the node running in the same pod (`http://127.0.0.1:$APP_PORT`, `APP_PORT` defaults to `8088`). If `ADMIN_TOKEN` is set (env), it sends `Authorization: Bearer <ADMIN_TOKEN>`; otherwise no header. If the secrets env file `$ADMIN_SECRETS_ENV_FILE` (default `/secrets/env`; `export NAME='value'` lines an init container writes and the node's start command sources, which a `kubectl exec` process does not inherit) exists, its `ADMIN_TOKEN`, `ADMIN_AUTH_REQUIRED` and `APP_PORT` override the env first, as for the node process; an unreadable or unparsable file is an error. With `ADMIN_AUTH_REQUIRED=true` and no token, commands fail (exit `1`) without sending a request. The token never leaves the pod and is never printed. Each call prints the HTTP status and response body, has a per-call timeout (`-timeout`, default `5m`, e.g. `nodebin admin -timeout 10m reload`), and exits non-zero on a non-2xx response or connection error. `nodebin admin help` prints the usage; invalid usage prints it and exits `2`.

```sh
kubectl exec <node-pod> -- nodebin admin reload
```

| Command                           | Request (`/api/v1`)                        |
| --------------------------------- | ------------------------------------------ |
| `config-sync`                     | `POST /config/sync`                        |
| `fetcher-start`, `-stop`, `-refresh`, `-update` | `POST /fetcher/{start,stop,refresh,update}` |
| `aggregator-start`, `-stop`, `-refresh`, `-update` | `POST /aggregator/{start,stop,refresh,update}` |
| `aggregator-activate <id>`        | `POST /aggregator/activate/<id>`           |
| `aggregator-deactivate <id>`      | `POST /aggregator/deactivate/<id>`         |
| `renew-signer`                    | `POST /aggregator/renew-signer`            |
| `host-sync`                       | `POST /host/sync`                          |
| `reload`                          | `config-sync`, then `fetcher-update`, then `aggregator-update`; stops at the first failure |
| `reload -full`                    | `config-sync`, then `fetcher-refresh`, then `aggregator-refresh`; stops at the first failure |

`reload` compares the synced config with what is running and restarts only the difference: the fetcher and local aggregator of each changed pair, and the connection of each exchange (or the fetcher of each DEX) whose feeds changed. A pair with a new source switches to it as soon as that source has data; what the pair read before runs until then. A changed exchange gets a new connection next to the old one, which is closed in the background once the new one delivers every feed they share that had a trade or order book update in the last minute, as completely as the old one did (volume, book), or after 30 s plus 1 s per feed (at most 4 min); if the new one delivers nothing, the old one stays. The command returns when all pairs switched: seconds, or a few minutes for a new source on an exchange that takes long to subscribe. Another fetcher command (e.g. a newer `reload`) ends that wait: pairs that did not switch yet stay on their old sources, and the first command fails. A pair's global aggregator (raft) restarts only if its `aggregateInterval` changed. Everything else, including the RPC connections and deactivated aggregators, stays as it is; if the fetcher or all aggregators are stopped, they are fully refreshed (started). `reload -full` restarts every pair and reconnects everything, e.g. after a change of environment.

`<id>` is a config ID from `GET /api/v1/config` (process-local, positive integer). A timed-out call may still complete on the node.

## Boot API

Boot API does not use PostgreSQL. Peers (`peers(id, url UNIQUE)`) are stored in a SQLite file.

| Env                | Description |
| ------------------ | ----------- |
| `BOOT_SQLITE_PATH` | Required. Path of the SQLite peer file, e.g. `/app/data/boot.db`. Put it on a persistent volume. Boot API refuses to start if unset. A missing file is created empty: nodes register themselves via `POST /api/v1/peer/sync` (at startup and on reconnect), and unreachable peers are removed every 10s. The directory must be writable (SQLite WAL files). |
| `BOOT_API_PORT`    | Optional, defaults to `8089`. |

`DATABASE_URL` is not used. The image runs `bootbin` directly (no migrations).

Peers can be inspected or seeded with the `peers` subcommand (`bootbin` in the image, `go run ./cmd/boot_api` locally):

```sh
bootbin peers list               # id<TAB>url
bootbin peers import peers.txt   # one multiaddr per line, known urls skipped, invalid line aborts; "-" reads stdin
```

### Migrating peers from PostgreSQL

Optional: a new empty file refills as nodes re-register. Nodes only call `/peer/sync` at startup and after a disconnect, so a new file stays empty until then; to keep the current mesh discoverable, import the old table once:

```sh
(
  set -euo pipefail
  psql -v ON_ERROR_STOP=1 -At "$OLD_DATABASE_URL" -c "SELECT url FROM peers ORDER BY id" \
    | BOOT_SQLITE_PATH=/app/data/boot.db bootbin peers import -
  BOOT_SQLITE_PATH=/app/data/boot.db bootbin peers list
)
```

The subshell stops at the first failure, so a failed export is not reported as `imported 0 new peers`.

Stale urls are removed by the refresh loop once Boot API runs.

## DAL

DAL does not use PostgreSQL. API keys are stored in a SQLite file and usage is exposed as Prometheus metrics.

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

### API

`GET /v2/symbols`, `GET /v2/feeds`, `GET /v2/feeds/history` and `/v2/ws` (WebSocket), all with `X-API-Key`; design and message formats in [#3075](https://github.com/Bisonai/orakl/issues/3075). Errors are `{"error": {"code", "message"}}` on every path. `/v2/ws` requests are counted in `dal_websocket_requests_total{key,method,result}`. A reverse proxy in front of DAL must forward WebSocket upgrades for `/v2/ws`. `GET /`, `/version` and `/metrics` need no key.

### Price history

`GET /v2/feeds/history?symbols=BTC-USDT,ETH-USDT` (`symbols` optional, default all) returns the stored history. `range` is `24h` (default) or `7d`; `step` (default `DAL_HISTORY_INTERVAL`) is a multiple of the interval and keeps the last value per step. Unknown symbols are 404, invalid parameters 400; with history off, 503.

```json
{"data": {"BTC-USDT": {"decimals": 8, "points": [{"time": 1700000000000, "value": "9876543210000"}]}}}
```

`time` is the window (or step) start in unix ms, `value` the raw value. A window without updates has no point. After a decimals change only points at the current decimals are returned. A request may cover at most 100k points (symbols x range/step), so all symbols with `range=7d` need `step=1h`. Responses are cached in memory for 1 minute per symbols/range/step, and concurrent identical requests share one query, so new samples can show up to a minute late.

### API keys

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

### Metrics

Served at `GET /metrics` on the API port (8090). `key` is the key description, `unknown` for a missing or invalid key, `unnamed` for a key with an empty description. `endpoint` is the route (e.g. `/v2/feeds`), `other` for unmatched paths. Descriptions equal to a reserved label (`unknown`, `error`, `unnamed`) or starting with `key_` are exported as `key_<description>`, so distinct descriptions never share a label. A key-store failure returns 503 (`key="error"`). `dal_websocket_subscriptions_total` counts new subscriptions to known symbols (repeats not counted).

`/metrics` needs no API key and exposes key descriptions with their traffic; do not expose it publicly.

- `dal_rest_requests_total{key, endpoint, status}`
- `dal_rest_request_duration_seconds{endpoint, status}` (histogram, until the response is written)
- `dal_websocket_connections_total{key}`
- `dal_websocket_active_connections{key}`
- `dal_websocket_subscriptions_total{key}` (valid symbols only)
- `dal_websocket_rejected_total{key}` (429, connection limit per key)
- `dal_websocket_handshake_failures_total{reason}` (`unauthorized` = 401, `key_store_error` = 503)

### Migrating keys from PostgreSQL

One-time export of the old `keys` table and import into a **new, empty** SQLite file. Usage history is not migrated.

```sh
(
  set -euo pipefail
  umask 077
  export_dir="$(mktemp -d)"
  trap 'rm -rf -- "$export_dir"' EXIT
  psql -v ON_ERROR_STOP=1 "$OLD_DATABASE_URL" -c "\copy (SELECT key, COALESCE(description, '') FROM keys ORDER BY id) TO '$export_dir/keys.csv' WITH CSV"
  test -s "$export_dir/keys.csv"
  DAL_SQLITE_PATH=/app/data/dal.db dalbin keys import "$export_dir/keys.csv"
  DAL_SQLITE_PATH=/app/data/dal.db dalbin keys list
)
```

The CSV holds live API keys, hence the private directory under `umask 077`, removed on exit. The subshell stops at the first failure (failed export, empty CSV, failed import), so it never finishes "successfully" with an empty key store.

Because `import` never deletes, re-running it against an existing file keeps keys that were revoked in PostgreSQL since the last run. To repeat the migration, delete the SQLite file first, or remove the revoked keys with `dalbin keys remove` and check `dalbin keys list` against PostgreSQL before cutover.

### DAL stream (SSE)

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

## Running tests

`go test ./...` passes with no services and no secrets (a few `pkg/checker/health` HTTP checks still need outbound internet to `example.com`):

```sh
go test ./...
```

- Redis: when `REDIS_HOST` is unset, tests start an in-process [miniredis](https://github.com/alicebob/miniredis) server and point `REDIS_HOST`/`REDIS_PORT` at it (`pkg/testutil/testenv`). With `REDIS_HOST` set they use that Redis (`REDIS_PORT` is then required).
- Everything else is skipped with the missing variables named in the skip message (`go test -v` shows them): Postgres tests need `DATABASE_URL`; chain, DAL and reporter tests need RPC URLs, contract addresses and keys; fetcher tests need the DEX chain websocket URLs.

To run the full set, set the variables the skips name, for example:

```sh
REDIS_HOST=localhost REDIS_PORT=6379 \
DATABASE_URL="postgresql://postgres:postgres@localhost:5432/orakl-test?search_path=public" \
ENCRYPT_PASSWORD=anything CHAIN=test \
KAIA_PROVIDER_URL=https://public-en-kairos.node.kaia.io \
ETH_PROVIDER_URL=wss://ethereum-sepolia-rpc.publicnode.com \
KAIA_WEBSOCKET_URL=wss://public-en.node.kaia.io/ws \
ETH_WEBSOCKET_URL=wss://ethereum-rpc.publicnode.com \
BSC_WEBSOCKET_URL=wss://bsc-rpc.publicnode.com \
POLYGON_WEBSOCKET_URL=wss://polygon-bor-rpc.publicnode.com \
JSON_RPC_URL=https://public-en-kairos.node.kaia.io \
SUBMISSION_PROXY_CONTRACT=<proxy address> \
SIGNER_PK=<whitelisted signer key> KAIA_REPORTER_PK=<funded key> ETH_REPORTER_PK=<funded key> \
go test ./...
```

`SIGNER_PK` must be whitelisted on `SUBMISSION_PROXY_CONTRACT`, and `KAIA_REPORTER_PK` must hold funds for the submission tests. Chain helper tests need a reporter key (`KAIA_REPORTER_PK` / `ETH_REPORTER_PK`) even for read-only calls. CI sets these per workflow (`.github/workflows/*.test.yaml`).

Set `REQUIRE_TEST_ENV=1` when the environment is supposed to be complete: missing variables then fail the test (same message, naming the variables) instead of skipping it, so a renamed or missing CI secret turns the run red. The push workflows that provide their tests' env set it (`node`, `reporter`, `dal`, `api`, `sentinel`, `raft`, `delegator` `.test.yaml`); leave it unset for runs without secrets. It is not derived from `CI=true`.

```sh
REQUIRE_TEST_ENV=1 go test ./pkg/dal/tests/   # fails: required env not set: KAIA_PROVIDER_URL, ...
```

miniredis does not expire keys with a TTL on wall-clock time, so TTL-dependent tests (e.g. `TestMSetObjectWithExp` in `pkg/db`) run only against a real Redis (`REDIS_HOST` set).

## Other Task Commands

### Unit Test

```sh
# Run all tests
task local:test
```

### Commands

```sh
# Run Boot API
task local:boot-api

# Run Admin API
task local:admin

# Run Node
task local:node
```

### Scripts

```sh
# Submission test: submit a single tx onchain
task local:script-submission

# Fetcher test: run api + fetcher
task local:script-fetcher-test

# Fetcher-aggregator test: run api + fetcher + aggregator
task local:script-fetcher-aggregator-test

# Test connection: check if nodes properly connect through boot api
task local:script-test-connection

# Test raft: run simple raft node to test its functionality
task local:script-test-raft
```

### CLI

```sh
# check if admin api is live
task local:check-api

# sync config
task local:sync

# refresh fetcher, trigger it after config sync. Execute only if service is running.
task local:refresh-fetcher

# refresh reporter, trigger it after adding wallet or json rpc. Execute only if service is running.
task local:refresh-reporter

# refresh aggregator, reloads aggregators and signers.
task local:refresh-aggregator

# add a wallet which triggers submission
task local:add-wallet PK=0x123

# get all registered wallets
task local:get-wallet

# remove wallet by id
task local:remove-wallet ID=10

# renew current signer
task local:renew-signer
```

## Troubleshooting

### `Kaia` package compile error

[Reference](https://github.com/klaytn/klaytn/issues/197#issuecomment-612597933)

1. Install C compilers

```sh
# use the appropriate command depending on the instance environment
sudo apt-get install -y g++-x86-64-linux-gnu libc6-dev-amd64-cross
```

2. Set variables

```sh
set CGO_ENABLED=1
set CC=[c cross compiler]
set GOOS=linux
set GOARCH=amd64
```

# Sentinel

# Orakl sentinel

Orakl sentinel is a service for monitoring Orakl Service.
It checks the service state regularly and sends a Slack message if required.

## Project Structure

- `cmd`: Holds the entry point (`./cmd/sentinel/main.go`) to run the service.
- `pkg/checker`: Packages with implementations

### Packages

- `pkg/alert`: Alert package to send Slack messages on request.
- `pkg/checker`: Checker implementations

### Setup `.env`

```sh
# Log level for running the application, options such as `debug`, `info`, `error` are possible
LOG_LEVEL=error
# Infra chain info, defaults to kairos (Kaia testnet)
CHAIN=kairos
# Health checker interval, defaults to 10s
HEALTH_CHECK_INTERVAL=10s
# Balance checker interval, this is balance update interval and defaults to 10s
BALANCE_CHECK_INTERVAL=10s
# Balance alarm interval, this is alarm interval and defaults to 30m
BALANCE_ALARM_INTERVAL=30m
# Minimal required balance for submitters, defaults to 25
SUBMITTER_ALARM_AMOUNT=25
# Minimal required balance for fee payer, defaults to 10000
DELEGATOR_ALARM_AMOUNT=10000

# (required) JSON RPC URL for onchain calls
JSON_RPC_URL=
# (required) Orakl API URL to retrieve reporter addresses
ORAKL_API_URL=
# (required) Orakl Node Admin URL to retrieve wallet addresses
ORAKL_NODE_ADMIN_URL=
# (required) Orakl Delegator URL to retrieve fee payer address
ORAKL_DELEGATOR_URL=
# (required) Slack webhook URL
SLACK_WEBHOOK_URL=
# (required) Submission proxy contract to read signer expiration
SUBMISSION_PROXY_CONTRACT=
```

## Checkers

A checker that panics or stops with an error is restarted with backoff (5 s to 1 min) while the others keep running; `orakl_sentinel_checker_failures_total{checker,reason}` (reason `panic` / `error`) counts it, so alert on its increase. Only a missing required setting, or a malformed `JSON_RPC_URL`, `BALANCE_WALLETS`, `CHAIN` or `PROXIES`, exits the process at startup; an unreachable RPC is retried. An invalid or non-positive check interval falls back to its default with a warning. `SIGHUP` reloads the feed config of the DAL and onchain checkers.

### Health Checker

Calls health check URLs regularly and sends an alarm if the service is not alive.

- Prerequisites

Ensure that JSON files are correctly defined in `./pkg/checker/health`.
The JSON file containing the health check URL can be generated by running the `./script/collect-healthcheck-urls` script.

```sh
go run ./script/collect-healthcheck-urls --chain={CHAIN} --kubeconfig={PATH_TO_KUBECONFIG} --context={K9S_CONTEXT}
```

Default values are as follows:

```sh
chain = "baobab"
kubeconfig = "/Users/${USER}/.kube/config"
contextName = "orakl-baobab-admin@bisonai"
```

### Balance Checker

Reads Orakl service wallets regularly and sends an alarm if the amount is less than the minimum.


### DAL Checker

Checks DAL service status over DAL API v2: REST freshness (`/v2/feeds`) and WebSocket pushes (`/v2/ws`). Every `orakl_dal_check_*` metric carries `api="v2"`; only `update` events count as pushes (snapshots never refresh a stale symbol). Endpoint overrides: `.env.sentinel.example`.

### Peers Checker

Check orakl node cluster peer counts

### Signer Checker

Check signer expirations from contracts

# Orakl Network API

## Structure

- `./cmd/api/main.go` : entrypoint to run api server
- `./pkg/api/utils/utils.go`: package containing utility functions
- `./pkg/api/{service}/route.go`: contains routes each calling its function in controller
- `./pkg/api/{service}/controller.go`: contains model and function referenced from endpoint
- `./pkg/api/{service}/queries.go`: contains query or query generator to call db
- `./pkg/api/tests/{service}_test.go`: contains test for each service

## Naming convention

### PascalCase

- exported(called outside package) function or variable
- struct

```go
type FeedInsertModel struct {...}
func GenerateGetListenerQuery(params map[string]string) string {...}
const (GetProxy = `SELECT * FROM proxies ORDER BY id asc;`)
```

### camelCase

- function and variables which is used within package

### CamelCase starting with Capital letter

- elements inside struct

```go
type ProxyInsertModel struct {
	Protocol int    `db:"protocol" json:"protocol" validate:"required"`
	Host     string `db:"host" json:"host" validate:"required"`
	Port     int    `db:"port" json:"port" validate:"required"`
	Location string `db:"location" json:"location"`
}
```

### Other rules

- some model starts with \_(underbar), it means that it's used within controller. Otherwise it means that its structure for request payload

```go
type ReporterInsertModel struct {} // struct taken from request body parameters
type _ReporterInsertModel struct {} // struct used when calling insert query
```

## Used libraries

### Api

- go-fiber (api framework)
- pgx (postgres client)
- gp-redis (redis client)

### DB migration tool

- go-migrate (db migration)

# How to run

## Prerequisites

### Install go

```bash
brew install go
```

### Install db

- Just as orakl-api, it requires postgres and redis

```bash
brew install postgresql
brew install redis
```

### Set .env

```bash
cp .env.example .env
```

- One thing that is different from orakl-api is when setting postgresql url, `?schema={schema}` should be `?search_path={schema}`.
- If port is not defined, api port will be 3000. Other environment variables are required.
- If `TEST_MODE` is true, some routes which aren't used in production will be accessable.

## Run

```bash
go run main.go
```

# How to run test

From root path run following command

```
go test ./tests -v
```

- `-v` is verbose option

## Run docker-compose from local environment

- Change api service's docker image into bisonai.com/orakl/apis
- And if there's `schema={}` in DB connection url in .api.env file update it into keyword `search_path={}`

# How to use DB migration tool

- This is meant for future development (ex. adding new column or table), don't run it on existing dbs

## Install golang-migrate

```bash
brew install golang-migrate
```

## Migrate commands

- Run commands from bisonai.com/orakl/api folder
- Write appropriate db connection url for each usecases
- Be careful on adding `sslmode=disbale`, if it has other option such as `?schema=public` add `&sslmode=disable` else add `?sslmode=disable`

### `migrate create`

create empty migration files with a pair of .up file and .down file

```bash
migrate create -ext sql -dir ./migrations -seq {migration_file_name}
```

### `migrate up`

```bash
migrate -database "postgres://{USER}@localhost:5432/orakl?sslmode=disable" -path ./migrations up
```

### `migrate down`

```bash
migrate -database "postgres://{USER}@localhost:5432/orakl?sslmode=disable" -path ./migrations down
```

### `migrate force`

Reference: https://github.com/golang-migrate/migrate/blob/0815e2d770003b4945a4bf86850fb92ca4b7cc5e/GETTING_STARTED.md#forcing-your-database-version

- If migration file contained an error, migrate will not let you run other migrations on the same database
- Once you know, you should force your database to a version reflecting its real state

```bash
migrate -database "postgres://{USER}@localhost:5432/orakl?sslmode=disable" -path ./migrations force ${VERSION}
```

## References

- https://gofiber.io/: go fiber
- https://github.com/jackc/pgx: pgx (postgres driver)
- https://github.com/redis/go-redis: go-redis
- https://github.com/golang/go/issues/27179: golang map doesn't preserve json key order, use json.rawMessage instead
- https://stackoverflow.com/questions/69762108/implementing-ethereum-personal-sign-eip-191-from-go-ethereum-gives-different-s: Keccak256Hash in golang
- https://github.com/golang-migrate/migrate: go-migrate
- https://github.com/golang-migrate/migrate/blob/master/database/postgres/TUTORIAL.md: Postgres migration tutorial
