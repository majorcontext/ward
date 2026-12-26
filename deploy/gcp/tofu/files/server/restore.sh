#!/bin/bash
set -euo pipefail
umask 077
# shellcheck source=lib.sh
. "${LIB:-/etc/ward/lib.sh}"

state=${STATE:-/mnt/disks/state}
new=$state/restore

# The file is on the disk, and its name too, before the next step begins.
record() {
  printf '%s\n' "$2" > "$state/$1.new"
  sync "$state/$1.new"
  mv "$state/$1.new" "$state/$1"
  sync "$state"
}

# Each step looks at what is on the disk, so a switch that lost its power goes on from there. It must end before ward starts,
# whatever restore_backup says now: in the middle of it there is no state, and ward would make an empty one.
finish_switch() {
  local stamp old
  [ -e "$state/switch" ] || return 0
  read -r stamp old < "$state/switch"
  if [ -e "$new" ]; then
    if [ -e "$state/ward" ]; then
      mv -T "$state/ward" "$state/$old"
      sync "$state"
    fi
    mv -T "$new" "$state/ward"
    sync "$state"
  fi
  # The clones are a cache, and ward makes them again. The time of the last backup is not true for this state.
  [ ! -e "$state/$old" ] || find "$state/$old" -mindepth 1 -maxdepth 1 ! -name 'state.db*' -exec rm -rf {} +
  rm -f "$state/last-backup"
  record restored "$stamp"
  rm "$state/switch"
  sync "$state"
  log "the backup $stamp is restored"
}

finish_switch
rm -rf "$new"
test -n "$RESTORE" || { rm -f "$state/restored"; exit 0; }
# The mark stays on the disk, so a later start does not bring the old state back again.
test "$(cat "$state/restored" 2> /dev/null)" != "$RESTORE" || exit 0

install -d -m 0700 -o 65532 -g 65532 "$new"
sum=$(outside -- cat "$OUTSIDE/complete/$RESTORE")
test -n "$sum" || { log "the backup $RESTORE has no mark"; exit 1; }
outside -- cat "$OUTSIDE/state/$RESTORE.db.gz" > "$new/state.db.gz"
test "$(sha256sum < "$new/state.db.gz")" = "$sum" || { log "the backup $RESTORE differs from its mark"; exit 1; }
gzip -d "$new/state.db.gz"
chown 65532:65532 "$new/state.db"
sync "$new/state.db" "$new" "$state"

record switch "$RESTORE before-$RESTORE-$(date -u +%Y%m%dT%H%M%SZ)-$RANDOM"
finish_switch
