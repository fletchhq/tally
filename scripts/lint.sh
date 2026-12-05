#!/usr/bin/env bash
# Runs golangci-lint with the repo's .golangci.yml over every module (root,
# stripe/, paddle/, nock/, quiver/, portal/, sight/, examples/saas/), with
# CGO_ENABLED=0. Exits non-zero on any finding.
#
#   scripts/lint.sh                  lint every module
#   scripts/lint.sh -- --fix         pass extra flags to golangci-lint
#
# GOLANGCI_LINT names the binary (default: golangci-lint on PATH). Its version
# must match GOLANGCI_LINT_VERSION.
set -euo pipefail

GOLANGCI_LINT_VERSION=2.15.0

cd "$(dirname "$0")/.."
root=$(pwd)

bin=${GOLANGCI_LINT:-golangci-lint}
if ! command -v "$bin" >/dev/null 2>&1; then
  echo "lint: $bin not found; install it with:" >&2
  echo "  go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v$GOLANGCI_LINT_VERSION" >&2
  exit 2
fi
have=$("$bin" version 2>/dev/null | sed -nE 's/.*version v?([0-9][^ ]*).*/\1/p')
if [ "$have" != "$GOLANGCI_LINT_VERSION" ]; then
  echo "lint: $bin is version ${have:-unknown}, want $GOLANGCI_LINT_VERSION" >&2
  exit 2
fi

extra=()
if [ "${1:-}" = -- ]; then
  shift
  extra=("$@")
fi

export CGO_ENABLED=0 GOWORK=off
fail=0
for m in . stripe paddle nock quiver portal sight examples/saas; do
  echo "==> $m"
  if ! (cd "$m" && "$bin" run --config "$root/.golangci.yml" ${extra[@]+"${extra[@]}"} ./...); then
    fail=1
  fi
done

if [ "$fail" -ne 0 ]; then
  echo "lint: findings above" >&2
fi
exit "$fail"
