# gonogo: post-deploy go/no-go check

A read-only CLI that compares the network's Prometheus metrics after a deploy
with the minutes before it and prints PASS / WARN / FAIL per check. It runs by
hand from a machine with kube access; it is not run in CI and not part of any
image.

## After a deploy, run

```sh
# 1. after a kairos deploy: pass -> propose mainnet, fail -> roll back kairos
go -C node run ./script/gonogo --net kairos --version v0.0.59
# 2. before approving mainnet: the same command, rerun
# 3. after a mainnet promotion
go -C node run ./script/gonogo --net mainnet --version v0.0.59
```

`--version` takes the full build version or its release prefix (`v0.0.59`
matches `v0.0.59.20261130.0040.843ed58`). Without it the running versions are
only listed.

Other services: `--service dal|delegator|sentinel|boot-api` checks version
(from `orakl_build_info` and, where reachable, the `/version` endpoint),
restarts, the service's own signal (DAL missing feeds; delegator successful
signs and errors; sentinel last successful poll) and newly firing alerts.
boot-api exports no metrics: only its `/version` is checked, and on mainnet it
has no endpoint reachable from here (`N/A`).

Other flags: `--json` (report for agents), `--wait` (sleep until the after
window is usable instead of exiting 2; a target that is still restarting
after 3 waits fails), `--context`, `--jobs`, `--prom-proxy`
(override the defaults below), `--record <dir>` (also save every Prometheus
response, used to record the test fixtures in `testdata/`).

| net | kube context | node jobs |
|---|---|---|
| kairos | `orakl-baobab-admin@bisonai` | `orakl-node`, `orakl-node-2` |
| mainnet | `orakl-cypress-admin@bisonai` | `orakl-node` (IDC), `orakl-node-kf` (GKE) |

Times are printed in the local time zone (`TZ=Asia/Seoul` for KST).

## Results and exit codes

- **PASS**: the check found nothing.
- **WARN**: worth a look, does not block (e.g. raft leader changes after the
  restart, a quiet feed whose inputs stopped).
- **FAIL**: blocks the promotion / means roll back.
- **N/A**: the data does not exist (e.g. cAdvisor CPU throttling on kairos and
  for GKE).

| exit | meaning |
|---|---|
| 0 | pass, warnings allowed |
| 1 | at least one FAIL |
| 2 | too early (rerun at the printed time or use `--wait`), tool error (kubectl, Prometheus), or nothing could be checked (all N/A) |

## How it works

All data comes from instant queries (`/api/v1/query`, `time=` for the
baseline) through `kubectl get --raw` on the Prometheus service proxy, plus
HTTP GETs of `/version` endpoints. Nothing is ever changed.

- **deploy** = the latest `process_start_time_seconds` across the target jobs.
  Jobs that started within 10 min before it belong to the same rollout; a job
  outside it warns (its own deploy is not covered by this run).
- **after** = deploy + 60 s until now; needs now >= deploy + 6 min. Counters
  (delegator errors, raft leader changes, signer failures) start 60 s after
  the earliest rollout start and are capped to the last hour; per-feed
  comparisons use the last 5 min.
- **before** = the 5 min ending 60 s before the earliest start of the rollout,
  so no `increase()` spans a restart.
- A feed is **quiet** when its local aggregate is stale (>= 60 s) on every
  node: its inputs stopped, so missing on-chain updates are expected and only
  warn. A feed that stopped updating on-chain while some node still has a fresh
  local aggregate (or no local aggregate series at all) is a regression and
  fails. Feeds with an expected interval >= 5 min are not judged by updates,
  and count as fresh on-chain within max(120 s, 2 × interval).
- Feed metrics (`orakl_onchain_*`, from the sentinel), DAL missing feeds and
  (for `--service node`) alerts are network-wide; `--jobs` only selects the
  node/service targets.

| check | FAIL | WARN |
|---|---|---|
| version | `orakl_build_info` version on a target != `--version` | |
| restarts | a replica started more than once since deploy - 10 min (in place, or more new pods than replicas) | a job not restarted by this rollout |
| updates per feed | feed updated before, 0 updates after, local aggregate fresh | same, but quiet |
| per-interval totals | | 15 s / 60 s feed totals drop > 10 % (quiet excluded) |
| fresh on-chain | non-quiet feed fresh before, not now | quiet ones |
| reporter | `min(orakl_node_reporter_up)` = 0 or missing | delegator errors after deploy |
| raft | | leader changes after deploy; elections/5 min more than doubled (and >= 3) |
| signer | signer rotation failures after deploy | |
| DAL | (`--service dal`) missing feeds > 0 or metric missing | missing feeds > 0 |
| alerts | an `Orakl*` alert firing now that was not firing before (pod/instance labels ignored) | (`--service`) new alerts of other jobs |
| CPU | | throttled periods > 10 % (namespace `orakl`, container `orakl-node`); N/A without cAdvisor data |
| http version | `/version` != `--version`; unreachable when it is the only version source and `--version` is given | `/version` unreachable |

## Tests

`go test ./script/gonogo/` replays responses recorded from live with
`--record` (`testdata/`, internal addresses and pod names dropped) and edits
them for the failure cases; it needs no cluster access.
