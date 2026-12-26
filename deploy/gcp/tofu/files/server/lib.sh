# shellcheck shell=bash
# Container-Optimized OS has no JSON tool, so these functions read the one field that they need from an answer of Google.
field() {
  sed -n "s/.*\"$1\" *: *\"\([^\"]*\)\".*/\1/p" | sed 1q
}

log() {
  printf '%s\n' "$*" >&2
}

# The token goes to curl on standard input, so no process list shows it.
call() {
  local token
  token=$(curl -sSf --max-time 10 --retry 3 -H 'Metadata-Flavor: Google' \
    "${METADATA_URL:-http://metadata.google.internal}/computeMetadata/v1/instance/service-accounts/default/token" | field access_token)
  test -n "$token" || return 1
  printf 'header = "Authorization: Bearer %s"\n' "$token" | curl -sS --max-time 20 -K - "$@"
}

secret() {
  local data
  data=$(call -f --retry 5 "${SECRETS_URL:-https://secretmanager.googleapis.com}/v1/projects/$PROJECT/secrets/$NAME-$1/versions/latest:access" | field data)
  test -n "$data" || return 1
  printf '%s' "$data" | base64 -d
}

# The alerts count these entries. NAME of the event is the only part that they read.
event() {
  local text
  text=$(printf '%s' "$2" | tr -c 'A-Za-z0-9 .,:;_/()-' ' ')
  log "$1: $text"
  call -f -o /dev/null -H 'Content-Type: application/json' --data-binary \
    "{\"logName\":\"projects/$PROJECT/logs/$NAME\",\"resource\":{\"type\":\"global\"},\"entries\":[{\"jsonPayload\":{\"event\":\"$1\",\"message\":\"$text\"}}]}" \
    "${LOGGING_URL:-https://logging.googleapis.com}/v2/entries:write" || log "the event $1 did not reach Cloud Logging"
}

# rclone with the key of the bucket outside Google. The arguments before -- are for the container engine.
outside() {
  local volumes=()
  while [ "$1" != -- ]; do volumes+=("$1"); shift; done
  shift
  (
    umask 077
    mkdir -p "${RUN:-/run/ward}"
    secret backup-key > "${RUN:-/run/ward}/backup-key"
  ) || return 1
  docker run --rm --interactive --memory 256m \
    --read-only --cap-drop ALL --security-opt no-new-privileges \
    --env-file /etc/ward/rclone.env \
    --volume "${RUN:-/run/ward}/backup-key:/key:ro" "${volumes[@]}" \
    "$RCLONE_IMAGE" "$@"
}
