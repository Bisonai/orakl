# Orakl Node service

Entry point of the oracle node (`nodebin`). Overview, quickstart and tests: [node/README.md](../../README.md).

## Setup `.env`

```sh
# Application port for the admin API, defaults to 8088
APP_PORT=<Your App Port>

# Optional metrics-only port (node); serves just GET /metrics (same as /api/v1/metrics), no auth, must differ from APP_PORT. Unset = disabled
METRICS_PORT=<Your Metrics Port>

# Optional admin API bearer token (env); when set, state-changing admin requests (not GET/HEAD/OPTIONS) need `Authorization: Bearer <token>`. Unset = no auth. See [Admin API auth](#admin-api-auth)
ADMIN_TOKEN=<Your Admin Token>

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

# Node SQLite state file, required (create it with `nodebin state init`)
NODE_SQLITE_PATH=<Path, e.g. ./node.db>

# Pinger priviliged set, not required from built image
WITHOUT_PING_PRIVILEGED=<Set true if running local>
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

The node's only state, the signer keyring (incl. rotation) and the latest round per config, lives in a SQLite file. Configs and feeds are held in memory, loaded from orakl-config at boot and on `POST /api/v1/config/sync` (applied by `/fetcher/update` and `/aggregator/update`, which restart only what changed, or by `/fetcher/refresh` and `/aggregator/refresh`, which restart every pair). Config IDs (`GET /api/v1/config`, used by `/aggregator/activate/:id`) are process-local.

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
