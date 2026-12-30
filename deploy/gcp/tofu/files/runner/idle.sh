#!/bin/bash
set -euo pipefail

work=${WORK:-/var/lib/ward-runner/work}
idle=${WARD_RUNNER_IDLE_DIR:-/run/ward-idle}

busy() {
  local entries containers
  entries=$(ls -A "$work") || return 0
  test -n "$entries" && return 0
  containers=$(timeout 20 docker ps --quiet --filter name=ward-check-) || return 0
  test -n "$containers"
}

# Only a runner that takes the shared lock creates this file.
if [ ! -f "$idle/leases" ]; then
  echo "idle shutdown needs $idle/leases; waiting for a runner that supports WARD_RUNNER_IDLE_DIR"
  until [ -f "$idle/leases" ]; do sleep 5; done
fi
exec 9< "$idle/leases"
while true; do
  before=$(stat -c %s "$idle/leases")
  quiet=0
  while [ "$quiet" -lt 120 ]; do
    if busy; then quiet=0; else quiet=$((quiet + 1)); fi
    sleep 5
  done
  # New readers can otherwise pass the writer indefinitely.
  touch "$idle/closed"
  flock -x 9
  after=$(stat -c %s "$idle/leases")
  if [ "$before" = "$after" ] && ! busy; then
    # The lock ends when this script exits, before systemd switches off the VM.
    break
  fi
  rm "$idle/closed"
  flock -u 9
done
echo "no check ran for 10 minutes, so the VM stops"
