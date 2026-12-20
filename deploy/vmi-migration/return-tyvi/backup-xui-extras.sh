#!/usr/bin/env bash
set -euo pipefail
umask 077
opts=(-o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=15)
src=/opt/tmi-return-20261201/xui-extras.tar
dst=/opt/tmi-xui-backup-20261202/xui-extras.tar
ssh "${opts[@]}" vmi "test ! -e '$src' && ! systemctl is-active --quiet x-ui && umask 077 && tar -C / -cf '$src' opt/3x-ui-customizations opt/tyvi-caddy/Caddyfile etc/systemd/system/x-ui.service.d"
ssh "${opts[@]}" vmi "cat '$src'" | ssh "${opts[@]}" tyvi "sudo -n tee '$dst' >/dev/null"
expected=$(ssh "${opts[@]}" vmi "sha256sum '$src'" | cut -d ' ' -f 1)
actual=$(ssh "${opts[@]}" tyvi "sudo -n sha256sum '$dst'" | cut -d ' ' -f 1)
[[ "$expected" =~ ^[a-f0-9]{64}$ && "$actual" == "$expected" ]]
ssh "${opts[@]}" tyvi "sudo -n tar -tf '$dst' >/dev/null && sudo -n chmod 600 '$dst'"
printf 'tmi x-ui settings and customizations copied; checksum verified.\n'
