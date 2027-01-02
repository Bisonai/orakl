# Delegator

Pays the transaction fees of the nodes' price submissions. A node sends its signed transaction, the delegator checks it, signs it as [fee payer](https://docs.kaia.io/learn/transactions/fee-delegation/) and returns it. The node then sends it to the chain.

It signs only if:

1. the request has a valid API token, and
2. the contract and function the transaction calls are on the allowlist.

Without tokens or allowlist entries, every request is refused.

## Settings

| Env | Description |
| --- | --- |
| `DELEGATOR_SQLITE_DIR` | Required. Directory of `config.db` (allowlist and tokens) and the daily transaction records. Put it on a persistent volume. The delegator refuses to start if `config.db` does not exist; `token add`, `allow add` and `allow import` create it. |
| `DELEGATOR_TX_RETENTION_DAYS` | Number of daily transaction files to keep. Default `7`, `0` keeps all. |
| `APP_PORT` | API port. Default `3000`. |
| `METRICS_ADDR` | Address of the metrics listener, e.g. `127.0.0.1:9100`. Unset = no metrics. |
| `PROVIDER_URL` | Kaia RPC URL, used only for the fee payer balance metric. Unset = no balance metric. |
| `DELEGATOR_FEEPAYER_PK` | Private key of the fee payer. If set, 1Password is not used. |
| `USE_1PASSWORD` | `true` reads the key from 1Password instead. |
| `OP_FEEPAYER_REF` | Where the key is in 1Password: `op://<vault>/<item>/<field>`. |
| `OP_SERVICE_ACCOUNT_TOKEN_FILE`, `OP_SERVICE_ACCOUNT_TOKEN` | 1Password service account token, as a file path (preferred) or directly. |

The settings are also read from a `.env` in the folder the delegator is started from; see [`.env.example`](.env.example).

If the key can't be loaded at startup, the delegator keeps running but can't sign, and tries again every 60 seconds.

## Run

From the repository root, with `delegatorbin` in the image instead of `go run ./cmd/delegator`:

```sh
export DELEGATOR_SQLITE_DIR=./delegator-data

# create a token for a node; it is printed only once
go run ./cmd/delegator token add my-node

# allow the submit function of a contract
go run ./cmd/delegator allow add <contract address> "submit(bytes32[],int256[],uint256[],bytes[])"

DELEGATOR_FEEPAYER_PK=<private key> go run ./cmd/delegator
```

On the node, set `DELEGATOR_URL` (e.g. `http://localhost:3000`) and `DELEGATOR_TOKEN`.

## Tokens and allowlist

```sh
delegatorbin token list             # name<TAB>created_at
delegatorbin token add <name>       # prints the token once; only its hash is stored
delegatorbin token remove <name>    # applies to the next request

delegatorbin allow list             # contract<TAB>selector<TAB>description
delegatorbin allow add <contract> <function> [description]
delegatorbin allow remove <contract> <function>
delegatorbin allow import <file.csv|->   # rows of contract,function[,description]; never removes entries
```

`<function>` is a signature or a 4-byte selector such as `0x1cb44dfc`. New allowlist entries apply at once. **Removed entries apply only after a restart**, because a running delegator remembers what it has approved.

## API

All `/sign` routes need `Authorization: Bearer <token>`.

| Route | Description |
| --- | --- |
| `POST /api/v1/sign/v2` | Checks and signs a transaction; returns it as `signedRawTx` |
| `GET /api/v1/sign/feePayer` | Address of the fee payer |
| `GET /api/v1/sign/initialize` | Loads the fee payer key again from its source |
| `GET /api/v1` | Name and version, for health checks |
| `GET /api/v1/version` | Build information |

A refused signing request gets `401` (token), `403` (not on the allowlist) or `400` (invalid transaction).

## Metrics

`GET /metrics` on `METRICS_ADDR`.

| Metric | Description |
| --- | --- |
| `orakl_delegator_sign_requests_total` | Signing requests by result and caller (token name) |
| `orakl_delegator_sign_duration_seconds` | Time to sign, successful requests only |
| `orakl_delegator_last_sign_success_timestamp_seconds` | Last successful signature |
| `orakl_delegator_fee_payer_balance` | Fee payer balance in KAIA |
| `orakl_delegator_fee_payer_balance_last_update_timestamp_seconds` | Last successful balance check |
| `orakl_delegator_allowlist_entries` | Number of allowlist entries |
| `orakl_delegator_store_errors_total` | SQLite errors by operation |
| `orakl_delegator_rpc_errors_total` | RPC errors of the balance check |
