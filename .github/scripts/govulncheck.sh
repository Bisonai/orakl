#!/usr/bin/env bash
# Fails on vulnerabilities reachable from our code, except the ones listed here.
# govulncheck has no ignore option, so its JSON output is filtered.
set -euo pipefail

# Only list what has no usable fix, and say why.
ignored=(
  GO-2025-4087 # gnark-crypto: the fixed version does not build with our kaia version
  GO-2026-4479 # pion/dtls/v2: no fixed version
)

out=$(mktemp)
trap 'rm -f "$out"' EXIT
# exits 0 with findings in JSON mode, non-zero only if the scan itself fails
govulncheck -format json ./... > "$out"

# A finding with a function in its trace is one our code calls.
found=$(jq -r 'select(.finding.trace[0].function) | .finding
  | [.osv, .trace[0].module, .trace[0].version, "fixed in: " + (.fixed_version // "none")] | @tsv' "$out" | sort -u)

new=$(grep -vwF "$(printf '%s\n' "${ignored[@]}")" <<< "$found" || true)
for id in "${ignored[@]}"; do
  grep -qwF "$id" <<< "$found" || echo "::warning::$id is no longer found, remove it from the ignore list"
done

if [ -n "$new" ]; then
  echo "::error::reachable vulnerabilities found, details: https://pkg.go.dev/vuln/<id>"
  echo "$new"
  exit 1
fi
echo "No new reachable vulnerabilities."
