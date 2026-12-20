#!/usr/bin/env bash
set -euo pipefail
ssh -o BatchMode=yes -o ConnectTimeout=15 vmi 'bash -se' <<'REMOTE'
test "$(hostname)" = vmi3802347
stage=/opt/vmi-activation-20261201-r3
test -f "$stage/activation.json"
test -e "$stage/network-before.txt" || sysctl net.core.default_qdisc net.ipv4.tcp_congestion_control > "$stage/network-before.txt"
modprobe tcp_bbr
install -m 644 /dev/null /etc/sysctl.d/90-vmi-bbr.conf
printf '%s\n' 'net.core.default_qdisc=fq' 'net.ipv4.tcp_congestion_control=bbr' > /etc/sysctl.d/90-vmi-bbr.conf
printf '%s\n' tcp_bbr > /etc/modules-load.d/vmi-bbr.conf
sysctl -p /etc/sysctl.d/90-vmi-bbr.conf
systemctl restart x-ui
systemctl is-active --quiet x-ui
test "$(sysctl -n net.ipv4.tcp_congestion_control)" = bbr
test "$(sysctl -n net.core.default_qdisc)" = fq
REMOTE
