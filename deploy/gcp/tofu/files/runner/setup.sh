#!/bin/bash
set -euo pipefail
# shellcheck disable=SC1091
. /etc/ward-runner/module.env

state=/var/lib/ward-runner
export DEBIAN_FRONTEND=noninteractive
mkdir -p "$state"

# An update in the middle of a check would restart the container engine, so only a change of the rollout updates.
systemctl disable --now apt-daily.timer apt-daily-upgrade.timer unattended-upgrades.service > /dev/null 2>&1 || true
new_rollout=
if [ "$(cat "$state/rollout" 2> /dev/null)" != "$ROLLOUT" ]; then
  new_rollout=yes
  apt="apt-get -q -y -o DPkg::Lock::Timeout=300"
  $apt update
  $apt upgrade
  $apt install --no-install-recommends bzip2 ca-certificates curl docker-cli docker.io nftables
fi

nft -f /etc/ward-runner/metadata.nft

if [ "$(cat "$state/runsc" 2> /dev/null)" != "$RUNSC_SHA512" ]; then
  curl -sSf --retry 5 -o "$state/gvisor.tar.bz2" "$RUNSC_URL"
  echo "$RUNSC_SHA512  $state/gvisor.tar.bz2" | sha512sum --check --quiet
  tar --no-same-owner -xjf "$state/gvisor.tar.bz2" -C /usr/local/bin
  rm "$state/gvisor.tar.bz2"
  echo "$RUNSC_SHA512" > "$state/runsc"
fi
mkdir -p /etc/docker
cat > /etc/docker/daemon.json.new <<JSON
{"runtimes": {"runsc": {"path": "/usr/local/bin/runsc", "runtimeArgs": ["--platform=$RUNSC_PLATFORM"]}}}
JSON
if ! cmp -s /etc/docker/daemon.json.new /etc/docker/daemon.json; then
  mv /etc/docker/daemon.json.new /etc/docker/daemon.json
  systemctl restart docker.service
fi

docker container prune --force > /dev/null
test -z "$new_rollout" || docker image prune --all --force > /dev/null
for image in "$WARD_IMAGE" "$CHECK_IMAGE"; do
  docker image inspect "$image" > /dev/null 2>&1 || docker pull --quiet "$image"
done
docker rm --force ward-program > /dev/null 2>&1 || true
docker create --name ward-program "$WARD_IMAGE" > /dev/null
docker cp ward-program:/usr/local/bin/ward /usr/local/bin/ward
docker rm ward-program > /dev/null

# A runner whose sandbox does not start would fail each check, and so each land.
docker run --rm --runtime runsc --network none --volume /usr/local/bin/ward:/ward:ro \
  --entrypoint /ward "$CHECK_IMAGE" version

id ward-runner > /dev/null 2>&1 || useradd --system --home-dir "$state" --shell /usr/sbin/nologin ward-runner
usermod --append --groups docker,kvm ward-runner

systemctl stop ward-runner.service > /dev/null 2>&1 || true
rm -rf "$state/work"
used=$(df --output=pcent "$state" | tail -n 1 | tr -dc 0-9)
if [ "$used" -ge 80 ]; then
  echo "the disk is $used % full, so the caches of the checks are deleted"
  rm -rf "$state/cache"
fi

ward runner install --ward-url "$WARD_URL" --kid "$KID" --motte-url "$MOTTE_URL" --image "$CHECK_IMAGE" \
  --concurrency "$CONCURRENCY" | tee "$state/install.log"
mkdir -p /etc/systemd/system/ward-runner.service.d
cat > /etc/systemd/system/ward-runner.service.d/module.conf <<UNIT
[Service]
Environment=WARD_RUNNER_MEMORY=$CHECK_MEMORY
UNIT

key=$(sed -n 's/.*WARD_TRUSTED_KEYS entry: {"kid":"[^"]*","key":"\([^"]*\)".*/\1/p' "$state/install.log")
test -n "$key"
curl -sSf --retry 5 -X PUT -H 'Metadata-Flavor: Google' --data "$key" \
  http://metadata.google.internal/computeMetadata/v1/instance/guest-attributes/ward/public-key

echo "$ROLLOUT" > "$state/rollout"
cp /etc/ward-runner/ward-idle.service /etc/systemd/system/
systemctl daemon-reload
systemctl start ward-runner.service ward-idle.service
