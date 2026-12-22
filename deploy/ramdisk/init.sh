#!/bin/sh
# Minimal PID 1 init for the marto-agent bootable ISO (UEFI + BIOS).
# Loads storage & network drivers, copies per-node /marto/config.json off the
# virtual media CD-ROM (then unmounts so Redfish can eject cleanly), brings up
# NICs, and execs the static Go marto-agent binary.

export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin

mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t devtmpfs devtmpfs /dev
mkdir -p /dev/pts /run/marto /tmp /mnt/marto-iso
mount -t devpts devpts /dev/pts 2>/dev/null || true
mount -t tmpfs tmpfs /run
mount -t tmpfs tmpfs /tmp
mount -t efivarfs efivarfs /sys/firmware/efi/efivars 2>/dev/null || true

# Load core storage, ISO9660, virtual-media CD, and server NIC/RAID drivers.
for mod in \
  sr_mod cdrom isofs nls_cp437 nls_iso8859_1 vfat ext4 \
  sd_mod nvme ahci megaraid_sas mpt3sas \
  virtio_pci virtio_blk virtio_scsi virtio_net \
  8021q bonding ipv6; do
  modprobe "$mod" 2>/dev/null || true
done

# Auto-load drivers for all discovered PCI hardware (Dell PERC, Broadcom, Intel, Mellanox, QEMU).
for alias_file in /sys/bus/pci/devices/*/modalias; do
  [ -r "$alias_file" ] || continue
  modprobe "$(cat "$alias_file")" 2>/dev/null || true
done

# Brief settle for USB/virtual-media CD-ROM enumeration.
sleep 2

# Read per-node config.json from the marto-agent ISO and unmount immediately
# so the BMC can cleanly eject virtual media after deployment.
for dev in /dev/sr0 /dev/sr1 /dev/cdrom /dev/vda /dev/sda; do
  [ -b "$dev" ] || continue
  if mount -t iso9660 -o ro "$dev" /mnt/marto-iso 2>/dev/null; then
    if [ -r /mnt/marto-iso/marto/config.json ]; then
      cp /mnt/marto-iso/marto/config.json /run/marto/config.json
      umount /mnt/marto-iso 2>/dev/null || true
      break
    fi
    umount /mnt/marto-iso 2>/dev/null || true
  fi
done

# Bring up loopback and all physical/virtual NICs (IPv6 SLAAC/RA activates automatically).
ip link set lo up 2>/dev/null || true
for nic in /sys/class/net/*; do
  n=$(basename "$nic")
  [ "$n" = "lo" ] && continue
  ip link set "$n" up 2>/dev/null || true
done

# Run marto-agent (static Go binary handles network_data.json, lookup, inspect, heartbeat, deploy).
/usr/local/bin/marto-agent --config /run/marto/config.json
rc=$?

echo "marto-agent exited with status $rc"
if grep -q "marto-debug=1" /proc/cmdline 2>/dev/null; then
  exec /bin/sh
fi

# Never exit PID 1 (would trigger a kernel panic).
while true; do sleep 60; done
