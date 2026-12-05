#!/usr/bin/env bash
# Runs one shard of the conformance suite: every test whose position in the
# sorted test list is SHARD modulo SHARDS. The suite's tests each build a full
# API handler and run one after another, so splitting them across machines is
# what makes CI fast; dealing round-robin from a sorted list keeps the shards
# even and stable as tests are added.
#
# Usage: conformance-shard.sh SHARD SHARDS [extra go test flags...]
# Run from the shadwayd module.
set -euo pipefail

shard="${1:?shard index}"
shards="${2:?shard count}"
shift 2

mapfile -t tests < <(go test -list '^Test' ./conformance | grep '^Test' | sort)
if [[ ${#tests[@]} -eq 0 ]]; then
  echo "conformance-shard: no tests found" >&2
  exit 1
fi

mine=()
for i in "${!tests[@]}"; do
  if (( i % shards == shard )); then
    mine+=("${tests[$i]}")
  fi
done
if [[ ${#mine[@]} -eq 0 ]]; then
  echo "conformance-shard: shard $shard of $shards has no tests"
  exit 0
fi

pattern="^($(IFS='|'; echo "${mine[*]}"))\$"
echo "conformance-shard: shard $shard of $shards runs ${#mine[@]} of ${#tests[@]} tests"
go test "$@" -run "$pattern" ./conformance
