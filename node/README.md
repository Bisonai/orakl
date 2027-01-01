# Orakl Node

Go module with all offchain services. Each service has its own README:

| Service | Entry point | What it does |
| --- | --- | --- |
| [Node](cmd/node/README.md) | `cmd/node` | Fetches prices, aggregates them with the other nodes and submits them onchain |
| [DAL](cmd/dal/README.md) | `cmd/dal` | Data Availability Layer: price API (REST and WebSocket) |
| [DAL stream](cmd/dal/README.md#dal-stream-sse) | `cmd/dal_stream` | Pushes DAL prices to browsers over Server-Sent Events |
| [Boot API](cmd/boot_api/README.md) | `cmd/boot_api` | Lets nodes find each other |
| Delegator | `cmd/delegator` | Signs transactions as fee payer |
| [Sentinel](cmd/sentinel/README.md) | `cmd/sentinel` | Monitors the other services |

## Introduction

Offchain aggregator performs the following steps to regularly submit data into the chain:

1. Fetch price data.
2. Send and receive data with other nodes, and aggregate all received data.
3. Submit aggregated data into the chain.

<figure><img src="./Node.drawio.svg" alt=""><figcaption><p>Set of `Admin`, `fetcher`, `aggregator`, and `reporter` runs in a single Orakl Node</p></figcaption></figure>

<figure><img src="./DAL.drawio.svg" alt=""><figcaption><p>Data Availability Layer</p></figcaption></figure>

## Project Structure

- `cmd`: Entry points.
- `pkg`: Implementation packages.
- `script`: Smoke tests to run by hand.
- `taskfiles`: Commands to run the services and tests.

## Quickstart

### Prerequisites

- Go: [Installation Guide](https://go.dev/doc/install)
- go-taskfile: [Installation Guide](https://taskfile.dev/installation/)
- Redis: [Installation Guide](https://redis.io/docs/install/install-redis/install-redis-on-linux/)

### Run Node

Follow these steps to set up and run the application:

1. **Set up the state**: Ensure Redis is running and create the node state file (`NODE_SQLITE_PATH=./node.db go run ./cmd/node state init`).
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

All settings: [cmd/node/README.md](cmd/node/README.md#setup-env).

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

Calls the admin API of a running node.

```sh
# check if admin api is live
task local:check-api

# sync config
task local:sync

# refresh fetcher, trigger it after config sync
task local:refresh-fetcher

# refresh aggregator, reloads aggregators and signers
task local:refresh-aggregator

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
