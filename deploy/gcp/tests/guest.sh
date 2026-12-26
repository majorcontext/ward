#!/bin/bash
# Runs in the guest at each boot, in the place of the agent of Google.
set -uo pipefail
url=http://169.254.169.254/computeMetadata/v1/instance
work=/var/lib/ward-runner/work
boot=$(($(cat /opt/boot 2> /dev/null || echo 0) + 1))
echo "$boot" > /opt/boot
failed=

check() {
  local want=$1 name=$2 got=pass
  shift 2
  "$@" > /dev/null 2>&1 || got=fail
  echo "$name: $got, want $want" | tee -a /opt/result
  test "$got" = "$want" || failed=yes
}

container() {
  local runtime=$1 method=$2 path=$3
  # shellcheck disable=SC1091
  docker run --rm --runtime "$runtime" "$(. /etc/ward-runner/module.env; echo "$CHECK_IMAGE")" python3 -c "
import urllib.request as u
u.urlopen(u.Request('$url/$path', b'x' if '$method' == 'PUT' else None, {'Metadata-Flavor': 'Google'}, method='$method'), timeout=5)"
}

containers() {
  for runtime in runc runsc; do
    check "$1" "$2: GET from a container of $runtime" container "$runtime" GET attributes/startup-script
    check "$1" "$2: PUT from a container of $runtime" container "$runtime" PUT guest-attributes/ward/forged
  done
}

rm -f /opt/result
grep -q metadata.google.internal /etc/hosts || echo "169.254.169.254 metadata.google.internal" >> /etc/hosts
if [ ! -e /dev/kvm ]; then
  mknod /dev/kvm c 10 232
  chgrp kvm /dev/kvm
  chmod 660 /dev/kvm
fi

# A directory that a switched-off VM left behind must not count as work.
mkdir -p "$work/check-left"
curl -sSf -H 'Metadata-Flavor: Google' "$url/attributes/startup-script" > /opt/startup.sh
check pass "startup script" bash -c 'bash /opt/startup.sh > /dev/console 2>&1'
check fail "a directory is left in the work directory" test -e "$work/check-left"
check pass "ward runner is active" systemctl is-active ward-runner.service
check pass "ward-idle is active" systemctl is-active ward-idle.service
check pass "GET from the host" curl -sSf -H 'Metadata-Flavor: Google' "$url/attributes/startup-script"
containers fail "with the rule"
if [ "$boot" = 1 ]; then
  nft delete table inet ward_metadata
  containers pass "without the rule"
fi

test -n "$failed" || echo "boot $boot passed" >> /opt/result
curl -sSf -X PUT -H 'Metadata-Flavor: Google' --data-binary @/opt/result "$url/guest-attributes/ward/result"
if [ -n "$failed" ]; then
  journalctl --no-pager -n 100 -u ward-runner -u ward-idle -u docker > /dev/console
  poweroff
elif [ "$boot" = 1 ]; then
  poweroff
else
  # The same 120 rounds of the idle service, but shorter.
  mkdir -p /opt/bin /etc/systemd/system/ward-idle.service.d
  printf '#!/bin/bash\nexec /bin/sleep 0.2\n' > /opt/bin/sleep
  chmod +x /opt/bin/sleep
  printf '[Service]\nEnvironment=PATH=/opt/bin:/usr/bin:/bin\n' > /etc/systemd/system/ward-idle.service.d/test.conf
  systemctl daemon-reload
  systemctl restart ward-idle.service
fi
