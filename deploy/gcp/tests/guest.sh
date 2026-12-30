#!/bin/bash
# Runs in the guest at each boot, in the place of the agent of Google.
set -uo pipefail
url=http://169.254.169.254/computeMetadata/v1/instance
work=/var/lib/ward-runner/work
GO_IMAGE=docker.io/library/golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a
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

# The same limits that ward runner gives a check with egress.
egress() {
  local runtime=$1 image=$2
  shift 2
  docker run --rm --init --runtime "$runtime" --network "${network:-ward-egress}" --user 65532:65532 --read-only \
    --tmpfs /tmp:rw,exec,nosuid,size=4g --cap-drop ALL --security-opt no-new-privileges -e HOME=/tmp \
    -e HTTPS_PROXY=http://192.168.254.1:3128 -e HTTP_PROXY=http://192.168.254.1:3128 "${mount[@]}" "$image" "$@"
}

python() {
  # shellcheck disable=SC1091
  egress "$1" "$(. /etc/ward-runner/module.env; echo "$CHECK_IMAGE")" python3 -c "import socket, urllib.request as u; $2"
}

reach() { python "$1" "socket.create_connection(('$2', $3), 5)"; }
direct() { python "$1" "u.build_opener(u.ProxyHandler({})).open('$2', timeout=20).read(1)"; }
lookup() { python "$1" "socket.getaddrinfo('proxy.golang.org', 443)"; }
fetch() { python "$1" "u.urlopen('$2', timeout=20).read(1)"; }

# Each refusal has a control on the default network, so that it does not pass for another reason.
egress_refusals() {
  local vm
  vm=$(hostname -I | cut -d ' ' -f 1)
  docker network create ward-control > /dev/null
  docker run --detach --rm --name peer --network ward-egress "$image" python3 -m http.server 8000 > /dev/null
  docker run --detach --rm --name control --network ward-control "$image" python3 -m http.server 8000 > /dev/null
  peer=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' peer)
  control=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' control)
  sleep 5
  for runtime in runc runsc; do
    check fail "egress: the metadata server over IPv6, $runtime" reach "$runtime" fd20:ce::254 22
    check pass "egress: a listed host, $runtime" fetch "$runtime" https://proxy.golang.org/golang.org/x/mod/@v/list
    check fail "egress: another host, $runtime" fetch "$runtime" https://example.com/
    check fail "egress: a listed host without TLS, $runtime" fetch "$runtime" http://proxy.golang.org/golang.org/x/mod/@v/list
    check fail "egress: the metadata server through the proxy, $runtime" fetch "$runtime" http://169.254.169.254/
    check fail "egress: the metadata server, $runtime" reach "$runtime" 169.254.169.254 80
    check fail "egress: an address of the internet, $runtime" reach "$runtime" 1.1.1.1 443
    check fail "egress: the name server, $runtime" lookup "$runtime"
    check fail "egress: the host on the bridge, $runtime" reach "$runtime" 192.168.254.1 22
    check fail "egress: the host in the VPC, $runtime" reach "$runtime" "$vm" 22
    check fail "egress: another check, $runtime" reach "$runtime" "$peer" 8000
    network=bridge
    check pass "control: an address of the internet, $runtime" reach "$runtime" 1.1.1.1 443
    check pass "control: another host, $runtime" direct "$runtime" https://example.com/
    check pass "control: a listed host without TLS, $runtime" direct "$runtime" http://proxy.golang.org/golang.org/x/mod/@v/list
    check pass "control: the name server, $runtime" lookup "$runtime"
    check pass "control: the host in the VPC, $runtime" reach "$runtime" "$vm" 22
    network=ward-control
    check pass "control: another container, $runtime" reach "$runtime" "$control" 8000
    network=
  done
  docker rm --force peer control > /dev/null
}

go_checks() {
  local name=$1 commit=$2 run=$3
  mkdir -p "/opt/src/$name" /opt/cache
  curl -sSfL "https://codeload.github.com/majorcontext/$name/tar.gz/$commit" | tar -xz --strip-components 1 -C "/opt/src/$name"
  chown -R 65532:65532 "/opt/src/$name" /opt/cache
  mount=(-v "/opt/src/$name:/work" -w /work -v /opt/cache:/cache -e GOCACHE=/cache/go-build -e GOMODCACHE=/cache/go-mod
    -e GOPROXY=https://proxy.golang.org -e GOFLAGS=-mod=readonly)
  egress runsc "$GO_IMAGE" sh -c "$run" > /dev/console 2>&1
}

rm -f /opt/result
mount=()
grep -q metadata.google.internal /etc/hosts || echo "169.254.169.254 metadata.google.internal" >> /etc/hosts
if [ ! -e /dev/kvm ]; then
  mknod /dev/kvm c 10 232
  chgrp kvm /dev/kvm
  chmod 660 /dev/kvm
fi

# A directory that a switched-off VM left behind must not count as work.
mkdir -p "$work/check-left"
curl -sSf -H 'Metadata-Flavor: Google' "$url/attributes/startup-script" > /opt/startup.sh
if [ "$boot" = 2 ]; then
  # The second file takes the blocks that the file system keeps for root.
  fallocate -l "$(df --output=avail -B 1 / | tail -n 1)" "$work/check-left/most"
  cat /dev/zero > "$work/check-left/rest" 2> /dev/null
  dd if=/dev/zero of=/opt/probe bs=1M count=1 conv=fsync 2> /dev/null && full=no || full=yes
fi
check pass "startup script" bash -c 'bash /opt/startup.sh > /dev/console 2>&1'
# The result file could not grow while the disk was full.
test "$boot" = 1 || check pass "the disk was full before the startup script" test "$full" = yes
check fail "a directory is left in the work directory" test -e "$work/check-left"
sha=$(curl -fsS -H 'Metadata-Flavor: Google' "$url/attributes/ward-sha")
check pass "setup installed the checkout" sha256sum --check - <<< "$sha  /usr/local/bin/ward"
check pass "ward runner is active" systemctl is-active ward-runner.service
check pass "ward-idle is active" systemctl is-active ward-idle.service
check pass "GET from the host" curl -sSf -H 'Metadata-Flavor: Google' "$url/attributes/startup-script"
containers fail "with the rule"
as_proxy() { runuser -u ward-egress -- curl -sSf -m 5 -H 'Metadata-Flavor: Google' "$url/attributes/startup-script"; }
check fail "with the rule: the metadata server from the user of the proxy" as_proxy
check pass "ward-egress is active" systemctl is-active ward-egress.service
if [ "$boot" = 1 ]; then
  # shellcheck disable=SC1091
  image=$(. /etc/ward-runner/module.env; echo "$CHECK_IMAGE")
  # The SSH server of the VM plays the metadata server, on its IPv6 address.
  ip address add fd20:ce::254/128 dev lo
  docker network create --ipv6 --subnet fd00:9::/64 ward-six > /dev/null
  six() {
    for runtime in runc runsc; do
      network=ward-six
      check "$1" "$2: the metadata server over IPv6, $runtime" reach "$runtime" fd20:ce::254 22
      network=
    done
  }
  egress_refusals
  six fail "with the rule"
  check pass "the Go checks of oriel" go_checks oriel 43dc552fdb4a74e03d6de707f5969505cf450051 'go build ./... && go vet ./... && go test -race ./...'
  check pass "the Go checks of tools" go_checks tools 74c058ba1c532d6c8f5ea07c36dcdb4d65504584 'go build ./... && go vet ./... && go test -race ./...'
  mount=()
  nft delete table inet ward_metadata
  six pass "without the rule"
  check pass "without the rule: the metadata server from the user of the proxy" as_proxy
  check pass "without the rule: the host on the bridge" reach runc 192.168.254.1 22
  containers pass "without the rule"
fi

test -n "$failed" || echo "boot $boot passed" >> /opt/result
curl -sSf -X PUT -H 'Metadata-Flavor: Google' --data-binary @/opt/result "$url/guest-attributes/ward/result"
if [ -n "$failed" ]; then
  journalctl --no-pager -n 100 -u ward-runner -u ward-idle -u ward-egress -u docker > /dev/console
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
