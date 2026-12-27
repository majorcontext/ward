# shellcheck shell=bash
# shellcheck source=lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

# The bucket is in the project, so rclone uses the account of the VM and no key.
outside() {
  local volumes=()
  while [ "$1" != -- ]; do volumes+=("$1"); shift; done
  shift
  docker run --rm --interactive --memory 256m \
    --read-only --cap-drop ALL --security-opt no-new-privileges \
    --env-file /etc/ward/rclone.env \
    "${volumes[@]}" \
    "$RCLONE_IMAGE" "$@"
}
