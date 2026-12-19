#!/usr/bin/env bash
# retry.sh COMMAND [ARG...]
#
# Runs COMMAND, and runs it again after a failure, waiting longer each time
# (5, 20, 45, then 80 seconds: five tries in all). For one-shot calls to a
# service, such as a GitHub or registry request, where a dropped connection says
# nothing about the answer.
#
# Only for a command that is safe to run twice: an upload that overwrites, a
# read. Never for one that creates something and would fail or duplicate the
# second time.
set -u

tries=5
n=1
until "$@"; do
  status=$?
  if [ "$n" -ge "$tries" ]; then
    echo "retry: giving up after $n tries: $*" >&2
    exit "$status"
  fi
  wait=$((n * n * 5))
  echo "retry: try $n failed (exit $status); waiting ${wait}s: $*" >&2
  sleep "$wait"
  n=$((n + 1))
done
