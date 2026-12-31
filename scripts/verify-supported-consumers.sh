#!/usr/bin/env bash
# Run from the candidate checkout. Keep both consumer checkouts and their
# dependency selections untouched, including when compilation fails.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
export GOWORK=off
unset ICU_HANDOFF_TEST_GOCMS GOCMS_AGENT_TOKEN ICU_HANDOFF_TEST_WARD
module=github.com/eruca/goagents

verify() (
  cd "$1"
  local file="$tmp/$2.mod" pin="$3"
  shift 3
  local selected
  selected="$(go list -mod=readonly -m -f '{{.Version}}{{if .Replace}} (replaced){{end}}' "$module")"
  if [[ "$selected" != "$pin" ]]; then
    echo "$PWD selects $selected, expected $pin" >&2
    exit 1
  fi
  cp go.mod "$file"
  cp go.sum "${file%.mod}.sum"
  echo "==> $PWD at $selected"
  go test -mod=readonly -modfile="$file" -race -count=1 "$@"
  go mod edit -modfile="$file" -replace="$module=$root"
  echo "==> $PWD with $root"
  go test -mod=mod -modfile="$file" -race -count=1 "$@"
)

if [[ $# != 2 ]]; then
  echo "usage: $0 /path/to/gocms /path/to/ninfer-4090" >&2
  exit 2
fi
verify "$1" gocms v0.8.1-0.20261122100148-218c6fc8a742 ./internal/handoff ./cmd/assistant
verify "$2" ninfer v0.8.0 ./internal/compaction
