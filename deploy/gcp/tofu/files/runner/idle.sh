#!/bin/bash
set -euo pipefail

work=${WORK:-/var/lib/ward-runner/work}

# ward runner makes the directory of a check before it fetches the tree, and removes it after the container ended.
busy() {
  test -n "$(ls -A "$work")" && return 0
  test -n "$(timeout 20 docker ps --quiet --filter name=ward-check-)"
}

quiet=0
while [ "$quiet" -lt 120 ]; do
  if busy; then quiet=0; else quiet=$((quiet + 1)); fi
  sleep 5
done
echo "no check ran for 10 minutes, so the VM stops"
