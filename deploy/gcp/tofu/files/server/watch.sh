#!/bin/bash
set -uo pipefail
# shellcheck source=lib.sh
. "${LIB:-/etc/ward/lib.sh}"

instance="${COMPUTE_URL:-https://compute.googleapis.com}/compute/v1/projects/$PROJECT/zones/$ZONE/instances/$RUNNER"
interval=${INTERVAL:-5}
minute=${MINUTE:-60}
long=${LONG:-600}
pause=${PAUSE:-30}
state_disk=${STATE:-/mnt/disks/state}

waiting=0
readable=yes
since=
starts=0
next=0
tick=$SECONDS
seen=no
state=

waiting_count() {
  curl -sf --max-time 4 "${METRICS_URL:-http://127.0.0.1:8080/metrics}" |
    sed -n 's/^ward_checks_waiting \([0-9][0-9.e+]*\)$/\1/p'
}

say_state() {
  test "$state" = "$1" || log "the runner is $1"
  state=$1
}

start_runner() {
  local answer code
  starts=$((starts + 1))
  if [ "$starts" -gt 1 ]; then
    log "the runner is still stopped after start $((starts - 1)): the zone can be out of capacity or the project out of quota, see the operations of the VM"
  fi
  answer=$(call -X POST -H 'Content-Length: 0' -w '\n%{http_code}' "$instance/start") || answer=$'\n000'
  code=${answer##*$'\n'}
  case $code in
    2??) log "start $starts of the runner is accepted" ;;
    *) log "start $starts of the runner is refused with $code: $(printf '%s' "${answer%$'\n'*}" | field message)" ;;
  esac
  next=$((SECONDS + (starts > 5 ? 20 : 2 ** (starts - 1)) * pause))
}

check_runner() {
  local status
  [ "$SECONDS" -ge "$next" ] || return 0
  status=$(call -f "$instance?fields=status" | field status)
  say_state "${status:-UNKNOWN}"
  case $status in
    TERMINATED) start_runner ;;
    RUNNING) starts=0 ;;
    '') next=$((SECONDS + pause)) ;;
  esac
}

backup_is_fresh() {
  local last age
  last=$(cat "$state_disk/last-backup" 2> /dev/null)
  [[ $last =~ ^[0-9]+$ ]] || return 1
  age=$(($(date +%s) - last))
  [ "$age" -ge 0 ] && [ "$age" -lt 93600 ]
}

while :; do
  waiting=$(waiting_count)
  case $waiting in
    '')
      # A missing sample means that the number is unknown. It starts nothing, and it does not end a wait.
      test "$readable" = no || log "ward_checks_waiting cannot be read"
      readable=no
      ;;
    *)
      test "$readable" = yes || log "ward_checks_waiting can be read again"
      readable=yes
      seen=yes
      if [ "$waiting" = 0 ]; then
        since='' starts=0 next=0
      else
        since=${since:-$SECONDS}
        test -z "$RUNNER" || check_runner
      fi
      ;;
  esac
  if [ $((SECONDS - tick)) -ge "$minute" ]; then
    tick=$SECONDS
    test "$seen" = no || event count_read "$waiting checks wait"
    seen=no
    ! backup_is_fresh || event backup_fresh "the last complete backup is younger than 26 hours"
    if [ -n "$since" ] && [ $((SECONDS - since)) -ge "$long" ]; then
      event check_waits "a check waits since $((SECONDS - since)) seconds"
    fi
  fi
  sleep "$interval"
done
