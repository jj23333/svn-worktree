#!/bin/sh
set -eu
project_dir=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
# A service cgroup also contains the detached shared-context watchers.
exec systemd-run --user --quiet --pipe --wait --collect \
  --working-directory="$project_dir" -p CPUQuota=60% -p MemoryMax=768M \
  -p MemorySwapMax=0 -p TasksMax=64 -p Nice=12 -p RuntimeMaxSec=15min \
  -E PATH="$PATH" -E TMPDIR=/dev/shm -E GOMAXPROCS=1 \
  go run -p 1 -trimpath ./benchmarks "$@"
