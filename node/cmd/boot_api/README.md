# Boot API

Peers (`peers(id, url UNIQUE)`) are stored in a SQLite file.

| Env                | Description |
| ------------------ | ----------- |
| `BOOT_SQLITE_PATH` | Required. Path of the SQLite peer file, e.g. `/app/data/boot.db`. Put it on a persistent volume. Boot API refuses to start if unset. A missing file is created empty: nodes register themselves via `POST /api/v1/peer/sync` (at startup and on reconnect), and unreachable peers are removed every 10s. The directory must be writable (SQLite WAL files). |
| `BOOT_API_PORT`    | Optional, defaults to `8089`. |

Peers can be inspected or seeded with the `peers` subcommand (`bootbin` in the image, `go run ./cmd/boot_api` locally):

```sh
bootbin peers list               # id<TAB>url
bootbin peers import peers.txt   # one multiaddr per line, known urls skipped, invalid line aborts; "-" reads stdin
```
