#!/bin/bash
# Boot Debian 13 twice with the startup script of the module, on a machine with KVM. QEMU gives the guest a metadata server
# at the real address. The guest has no KVM of its own, so gVisor runs on systrap and /dev/kvm is only a device file.
set -euo pipefail
cd "$(dirname "$0")"

image=https://cloud.debian.org/images/cloud/trixie/latest/debian-13-genericcloud-amd64.qcow2
python=$(sed -n 's/.*default *= "\(.*python:.*\)"/\1/p' ../tofu/variables.tf)
version=$(sed -n '/^variable "runsc"/,/^}/s/^ *version = "\(.*\)"/\1/p' ../tofu/variables.tf)
sha512=$(sed -n '/^variable "runsc"/,/^}/s/^ *sha512  = "\(.*\)"/\1/p' ../tofu/variables.tf)

dir=$(mktemp -d)
mkdir "$dir"/{attributes,guest,seed}
trap 'kill $(jobs -p) 2> /dev/null; rm -rf "$dir"' EXIT

for file in setup.sh idle.sh metadata.nft ward-idle.service egress.py ward-egress.service; do
  cp "../tofu/files/runner/$file" "$dir/attributes/ward-${file//./-}"
done
cp ../tofu/files/runner/startup.sh "$dir/attributes/startup-script"
cat > "$dir/attributes/ward-module-env" <<ENV
WARD_URL=http://127.0.0.1:9
MOTTE_URL=http://127.0.0.1:9
KID=ward-runner
WARD_IMAGE=ward:checkout
CHECK_IMAGE=$python
CHECK_MEMORY=1g
CHECK_DISK=5
CONCURRENCY=1
IMAGE_CACHE=false
EGRESS_HOSTS='proxy.golang.org sum.golang.org'
ROLLOUT=1
RUNSC_URL=https://storage.googleapis.com/gvisor/releases/release/$version/x86_64/gvisor.tar.bz2
RUNSC_SHA512=$sha512
RUNSC_PLATFORM=systrap
ENV

mkdir -p "$dir/root/usr/local/bin"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$dir/root/usr/local/bin/ward" ../../../cmd/ward
tar -C "$dir/root" -czf "$dir/attributes/ward-image" usr
sha256sum "$dir/root/usr/local/bin/ward" | cut -d ' ' -f 1 > "$dir/attributes/ward-sha"
cat >> "$dir/attributes/ward-module-env" <<'ENV'
# Setup removes unused images before the first pull.
docker() {
  if [ "$*" = "pull --quiet ward:checkout" ]; then
    curl -fsS -H 'Metadata-Flavor: Google' http://169.254.169.254/computeMetadata/v1/instance/attributes/ward-image |
      command docker import --change 'ENTRYPOINT ["/usr/local/bin/ward"]' - ward:checkout
  else
    command docker "$@"
  fi
}
ENV

cat > "$dir/seed/meta-data" <<< "instance-id: runner"
{
  echo '#cloud-config'
  echo 'write_files:'
  echo '  - path: /etc/systemd/system/guest.service'
  echo '    content: |'
  sed 's/^/      /' guest.service
  echo '  - path: /opt/guest.sh'
  echo '    content: |'
  sed 's/^/      /' guest.sh
  echo 'runcmd: ["systemctl daemon-reload", "systemctl enable guest.service", "systemctl start --no-block guest.service"]'
} > "$dir/seed/user-data"
genisoimage -quiet -output "$dir/seed.iso" -volid cidata -joliet -rock "$dir/seed"

curl -sSfL -o "$dir/disk.qcow2" "$image"
qemu-img resize -q "$dir/disk.qcow2" 20G
go build -o "$dir/fakemetadata" ./fakemetadata
"$dir/fakemetadata" 127.0.0.1:8169 "$dir/attributes" "$dir/guest" &

for boot in 1 2; do
  echo "== boot $boot"
  # The guest switches itself off. After the second boot only the idle service does that.
  timeout 1500 qemu-system-x86_64 -enable-kvm -cpu host -smp 4 -m 8192 -nographic -no-reboot \
    -drive "file=$dir/disk.qcow2,if=virtio" -drive "file=$dir/seed.iso,if=virtio,format=raw,readonly=on" \
    -device virtio-net-pci,netdev=net \
    -netdev "user,id=net,net=169.254.169.0/24,guestfwd=tcp:169.254.169.254:80-cmd:nc 127.0.0.1 8169" < /dev/null || {
      status=$?
      if [ "$status" = 124 ]; then echo "boot $boot: the VM did not power off in 1500 seconds" >&2; fi
      exit "$status"
    }
  cat "$dir/guest/result"
  test "$(tail -n 1 "$dir/guest/result")" = "boot $boot passed"
  test "$(wc -c < "$dir/guest/public-key")" = 2604
  cp "$dir/guest/public-key" "$dir/key$boot"
  rm "$dir/guest/result" "$dir/guest/public-key"
done
cmp "$dir/key1" "$dir/key2"
echo "the VM switched itself off, and the key stayed the same"
