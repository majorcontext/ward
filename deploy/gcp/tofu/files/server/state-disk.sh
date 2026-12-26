#!/bin/bash
set -euo pipefail

device=${DEVICE:-/dev/disk/by-id/google-state}
state=${STATE:-/mnt/disks/state}
mountpoint -q "$state" && exit 0

found=0
blkid -p "$device" > /dev/null || found=$?
case $found in
  0) e2fsck -p "$device" || test $? -eq 1 ;;
  2)
    # blkid says the same of an empty disk and of a file system whose first block is damaged, so only a disk that is zero to
    # its last byte is new.
    data=$(LC_ALL=C tr -d '\0' < "$device" | wc -c) || data=unreadable
    if [ "$data" != 0 ]; then
      echo "the state disk is not empty and holds no file system that blkid knows, so it is not formatted: $data" >&2
      exit 1
    fi
    mkfs.ext4 -q -m 0 "$device"
    ;;
  *) echo "cannot read the state disk" >&2; exit 1 ;;
esac

mkdir -p "$state"
mount -o nodev,nosuid,noexec "$device" "$state"
resize2fs "$device"
