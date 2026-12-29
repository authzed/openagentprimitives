#!/bin/sh
# Fixed, bounded acceptance-only boot diagnostics. No credentials or journal dump.
set -u
printf 'ACCEPTANCE_DIAGNOSTICS_BEGIN\n'
for iface in /sys/class/net/*; do
  [ -e "$iface/device" ] || continue
  name=${iface##*/}
  mac=$(cat "$iface/address")
  ip -4 -o addr show dev "$name" scope global | awk -v mac="$mac" '{split($4,a,"/"); print "ACCEPTANCE_NETWORK=" mac "," a[1]}'
done
for unit in ssh.service ssh.socket systemd-networkd.service apguest.service; do
  state=$(systemctl is-active "$unit" 2>/dev/null || true)
  printf 'ACCEPTANCE_UNIT=%s,%s\n' "$unit" "$state"
done
if /usr/sbin/sshd -t 2>/tmp/acceptance-sshd-check; then
  printf 'ACCEPTANCE_SSHD_CHECK=0\n'
else
  printf 'ACCEPTANCE_SSHD_CHECK=%s\n' "$?"
fi
head -c 2048 /tmp/acceptance-sshd-check
rm -f /tmp/acceptance-sshd-check
ss -ltn 'sport = :22' | head -c 2048
printf '\nACCEPTANCE_DIAGNOSTICS_END\n'
