#!/bin/bash
# Google runs this script at each start of the VM. When the setup fails, the VM must not stay on until the hard limit.
set -uo pipefail

fetch() {
  curl -sSf --retry 5 -H 'Metadata-Flavor: Google' \
    "http://metadata.google.internal/computeMetadata/v1/instance/attributes/$1"
}

# A full disk refuses each write, so what the checks of the last boot left goes first.
systemctl stop ward-runner.service > /dev/null 2>&1
rm -rf /var/lib/ward-runner/work /var/lib/ward-runner/cache
systemctl reset-failed docker.service > /dev/null 2>&1
timeout 120 systemctl start docker.service > /dev/null 2>&1

mkdir -p /etc/ward-runner
for file in module.env setup.sh idle.sh metadata.nft ward-idle.service egress.py ward-egress.service; do
  fetch "ward-${file//./-}" > "/etc/ward-runner/$file" || { echo "cannot read $file"; shutdown -P +10; exit 1; }
done

if ! timeout 2400 bash /etc/ward-runner/setup.sh; then
  echo "the setup of the runner failed, so the VM stops in 10 minutes"
  systemctl stop ward-runner.service
  shutdown -P +10
  exit 1
fi
