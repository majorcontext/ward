#!/bin/bash
set -euo pipefail
umask 077
# shellcheck source=lib.sh
. "${LIB:-/etc/ward/lib.sh}"

state=${STATE:-/mnt/disks/state}
work=$state/backup
mountpoint -q "$state"
test -f "$state/ward/state.db"
docker rm --force ward-backup-copy > /dev/null 2>&1 || true
rm -rf "$work"
install -d -m 0700 -o 65532 -g 65532 "$work"
trap 'rm -rf "$work"' EXIT

docker run --rm --name ward-backup-copy --network none --user 65532:65532 --memory 256m \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  --volume "$state/ward:/data" \
  --volume "$work:/work" \
  --volume "${BACKUP:-/etc/ward/backup.py}:/backup.py:ro" \
  "$PYTHON_IMAGE" python3 -I /backup.py /data/state.db /work/state.db

stamp=$(date -u +%Y%m%dT%H%M%SZ)
sum=$(sha256sum < "$work/state.db.gz")
outside --volume "$work/state.db.gz:/state.db.gz:ro" -- copyto /state.db.gz "$OUTSIDE/state/$stamp.db.gz"
test "$(outside -- cat "$OUTSIDE/state/$stamp.db.gz" | sha256sum)" = "$sum" || { log "the copy outside differs"; exit 1; }

# Only a copy with this mark is complete.
printf '%s\n' "$sum" | outside -- rcat "$OUTSIDE/complete/$stamp"
date +%s > "$state/last-backup.new"
sync "$state/last-backup.new"
mv "$state/last-backup.new" "$state/last-backup"
event backup_complete "backup $stamp is complete"
