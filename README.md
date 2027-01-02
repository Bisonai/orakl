# Orakl Network

Orakl Network is an oracle on the [Kaia](https://kaia.io) blockchain. It collects prices from many sources, agrees on one value and makes it available to smart contracts (push) and over an API (pull).

This repository holds the services, written in Go, and the smart contracts. To use Orakl price feeds, start with the [documentation](https://orakl.network/docs).

## How it works

1. Several **nodes** fetch prices, aggregate them together and sign the result.
2. The nodes submit the signed prices to the **contracts** on Kaia.
3. The **DAL** (Data Availability Layer) serves the same signed prices over REST and WebSocket.

## Services

| Service | Code | What it does |
| --- | --- | --- |
| [Node](cmd/node/README.md) | `cmd/node` | Fetches and aggregates prices, submits them onchain |
| [DAL](cmd/dal/README.md) | `cmd/dal` | Price API (REST and WebSocket) |
| [DAL stream](cmd/dal/README.md#dal-stream-sse) | `cmd/dal_stream` | Pushes DAL prices to browsers (Server-Sent Events) |
| [Boot API](cmd/boot_api/README.md) | `cmd/boot_api` | Lets nodes find each other |
| [Delegator](cmd/delegator/README.md) | `cmd/delegator` | Pays the transaction fees of the nodes' submissions |
| [Sentinel](cmd/sentinel/README.md) | `cmd/sentinel` | Monitors the other services |

To run or test them, see [cmd/README.md](cmd/README.md).

## Contracts

| Version | Status |
| --- | --- |
| [v0.2](contracts/v0.2/README.md) | Current: `Feed`, `FeedProxy`, `FeedRouter`, `SubmissionProxy` |
| [v0.1](contracts/v0.1/README.md) | Older version, replaced by v0.2 |

Both are published as [`@bisonai/orakl-contracts`](https://www.npmjs.com/package/@bisonai/orakl-contracts); building them is described in [contracts/README.md](contracts/README.md). Audit reports are in [`audit`](audit).

## Repository layout

| Path | Content |
| --- | --- |
| `cmd` | Entry point of each service |
| `pkg` | Go packages shared by the services |
| `taskfiles` | `task` commands to run and test the services |
| `contracts` | Smart contracts and their addresses |
| `dockerfiles` | One image per service |
| `audit` | Contract audit reports |

[AGENTS.md](AGENTS.md) has the rules for working in this repository and for releasing.

## License

[MIT](LICENSE)
