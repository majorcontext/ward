#!/bin/bash
set -euo pipefail
umask 077
# shellcheck source=lib.sh
. "${LIB:-/etc/ward/lib.sh}"

# Only here, after the restore, may an empty state begin.
install -d -m 0700 -o 65532 -g 65532 /mnt/disks/state/ward
rm -rf /run/ward/secrets
install -d -m 0700 -o 65532 -g 65532 /run/ward/secrets /var/lib/ward/tmp
for name in $SECRET_NAMES; do
  secret "$name" > "/run/ward/secrets/$name" || { log "the secret $NAME-$name has no version yet"; exit 1; }
  chown 65532:65532 "/run/ward/secrets/$name"
done

memory=$(awk '/^MemTotal:/ { print int($2 * 0.75) }' /proc/meminfo)

exec docker run --rm --name ward \
  --publish 8080:8080 \
  --memory "${memory}k" \
  --read-only --cap-drop ALL --security-opt no-new-privileges \
  --env-file /etc/ward/environment \
  --volume /mnt/disks/state/ward:/data \
  --volume /run/ward/secrets:/secrets:ro \
  --volume /var/lib/ward/tmp:/tmp \
  "$WARD_IMAGE"
