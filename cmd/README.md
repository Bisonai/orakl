# Running and testing the services

What each service does: [README.md](../README.md#services). Settings of each service are in its own README.

## Run a node locally

You need [Go](https://go.dev/doc/install) (version in [`go.mod`](../go.mod)), a C compiler, [Task](https://taskfile.dev/installation/) and a running [Redis](https://redis.io/docs/latest/operate/oss_and_stack/install/).

The node reads its feed list from a private configuration repository. Without access to it (`CONFIG_GITHUB_*` below), the node can't load any feeds.

Run everything from the repository root.

1. Copy the settings templates:

   ```sh
   cp cmd/node/.env.example cmd/node/.env
   cp cmd/boot_api/.env.example cmd/boot_api/.env
   ```

2. In `cmd/boot_api/.env`, set `BOOT_SQLITE_PATH` (peer file, e.g. `./boot.db`) and `PRIVATE_NETWORK_SECRET` (any text, the same as for the node). Then set in `cmd/node/.env`:

   | Setting | Value |
   | --- | --- |
   | `NODE_SQLITE_PATH` | State file of the node, e.g. `./node.db` |
   | `CHAIN` | `kairos` |
   | `APP_PORT` | `8088` |
   | `REDIS_HOST`, `REDIS_PORT` | `localhost`, `6379` |
   | `KAIA_PROVIDER_URL` | `https://public-en-kairos.node.kaia.io` |
   | `SUBMISSION_PROXY_CONTRACT` | `0x284E7E442d64108Bd593Ec4b41538dCE5aEdA858` (test contract on kairos) |
   | `ENCRYPT_PASSWORD` | Any text |
   | `PRIVATE_NETWORK_SECRET` | The same as for the Boot API |
   | `SIGNER_PK` | Signer key, whitelisted on the `SUBMISSION_PROXY_CONTRACT` |
   | `KAIA_REPORTER_PK` | Key that sends the transactions |
   | `CONFIG_GITHUB_APP_CLIENT_ID`, `CONFIG_GITHUB_INSTALLATION_ID`, `CONFIG_GITHUB_APP_KEY` | Access to the feed configuration |

   All settings: [node/README.md](node/README.md#setup-env).

3. Create the state file:

   ```sh
   NODE_SQLITE_PATH=./node.db go run ./cmd/node state init
   ```

4. Start the Boot API, then the node in a second shell:

   ```sh
   task local:boot-api
   task local:node
   ```

Each `task` command reads the `.env` in the folder of its service (`cmd/<service>/.env`); start from the `.env.example` there.

`task --list-all` shows all commands, including those that call the admin API of a running node (`local:check-api`, `local:sync`, `local:refresh-fetcher`, `local:refresh-aggregator`, `local:renew-signer`).

## Running tests

`go test ./...` passes with no services and no secrets (a few `pkg/checker/health` HTTP checks still need outbound internet to `example.com`):

```sh
go test ./...
```

- Redis: when `REDIS_HOST` is unset, tests start an in-process [miniredis](https://github.com/alicebob/miniredis) server and point `REDIS_HOST`/`REDIS_PORT` at it (`pkg/testutil/testenv`). With `REDIS_HOST` set they use that Redis (`REDIS_PORT` is then required).
- Everything else is skipped with the missing variables named in the skip message (`go test -v` shows them): chain, DAL and reporter tests need RPC URLs, contract addresses and keys; fetcher tests need the DEX chain websocket URLs.

To run the full set, set the variables the skips name, for example:

```sh
REDIS_HOST=localhost REDIS_PORT=6379 \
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

`SIGNER_PK` must be whitelisted on `SUBMISSION_PROXY_CONTRACT`, and `KAIA_REPORTER_PK` must hold funds for the submission tests. Chain helper tests need a reporter key (`KAIA_REPORTER_PK` / `ETH_REPORTER_PK`) even for read-only calls. CI sets these per workflow (`.github/node-integration.json`).

Set `REQUIRE_TEST_ENV=1` when the environment is supposed to be complete: missing variables then fail the test (same message, naming the variables) instead of skipping it, so a renamed or missing CI secret turns the run red. The CI components that provide their tests' env set it (`.github/node-integration.json`); leave it unset for runs without secrets. It is not derived from `CI=true`.

```sh
REQUIRE_TEST_ENV=1 go test ./pkg/dal/tests/   # fails: required env not set: KAIA_PROVIDER_URL, ...
```

miniredis does not expire keys with a TTL on wall-clock time, so TTL-dependent tests (e.g. `TestMSetObjectWithExp` in `pkg/db`) run only against a real Redis (`REDIS_HOST` set).
