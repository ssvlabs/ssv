#!/usr/bin/env bash
set -eo pipefail

echo -e "\033[36mINFO\033[0m [ssvnode-test-deps] Verifying ssvnode does not link test helpers"

# ssv-spec's testingutils runs a costly package init (~0.8 s on every start) and testify/mock pulls in objx, so
# both belong in tests only. Lists the dependencies the way the Dockerfile builds ssvnode.
OUT="$(
  GOOS=linux go list -tags blst_enabled -deps ./cmd/ssvnode \
    | grep -E '^github.com/ssvlabs/ssv-spec/types/testingutils($|/)|^github.com/stretchr/testify/mock$' || true
)"

if [[ -n "$OUT" ]]; then
  echo "$OUT"
  echo -e "\033[31mERROR\033[0m [ssvnode-test-deps] ssvnode links test helpers: use them from _test.go files or test-only packages"
  exit 1
fi

echo -e "\033[32mINFO\033[0m [ssvnode-test-deps] Test dependency check passed"
