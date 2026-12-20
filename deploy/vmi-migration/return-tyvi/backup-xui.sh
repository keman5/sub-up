#!/usr/bin/env bash
set -euo pipefail
umask 077
opts=(-o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=15)
source_dir=/opt/tmi-return-20261201
backup_dir=/opt/tmi-xui-backup-20261202
archive=xui-complete.tar
ssh "${opts[@]}" vmi "bash -s -- '$source_dir' '$archive'" <<'REMOTE'
set -euo pipefail
source_dir=$1 archive=$2
[ "$(hostname)" = vmi3802347 ]
! systemctl is-active --quiet x-ui
[ -d /etc/x-ui ] && [ -d /usr/local/x-ui ] && [ -f /etc/systemd/system/x-ui.service ]
python3 - <<'PY'
import sqlite3
with sqlite3.connect('file:/etc/x-ui/x-ui.db?mode=ro',uri=True) as c:
    assert c.execute('pragma integrity_check').fetchone()[0]=='ok'
PY
umask 077
[ ! -e "$source_dir/$archive" ] || { echo 'Existing archive requires review' >&2; exit 1; }
tar -C / -cf "$source_dir/$archive" etc/x-ui usr/local/x-ui etc/systemd/system/x-ui.service
sha256sum "$source_dir/$archive" | cut -d ' ' -f 1 > "$source_dir/$archive.sha256"
REMOTE
ssh "${opts[@]}" tyvi "sudo -n bash -s -- '$backup_dir'" <<'REMOTE'
set -euo pipefail
[ "$(hostname)" = vps-tyvi ]
[ ! -e "$1" ] || { echo 'Existing backup requires review' >&2; exit 1; }
install -d -m 700 "$1"
REMOTE
ssh "${opts[@]}" vmi "cat '$source_dir/$archive'" | ssh "${opts[@]}" tyvi "sudo -n tee '$backup_dir/$archive' >/dev/null"
expected=$(ssh "${opts[@]}" vmi "cat '$source_dir/$archive.sha256'")
[[ "$expected" =~ ^[a-f0-9]{64}$ ]]
actual=$(ssh "${opts[@]}" tyvi "sudo -n sha256sum '$backup_dir/$archive'" | cut -d ' ' -f 1)
[[ "$expected" == "$actual" ]]
ssh "${opts[@]}" tyvi "sudo -n tar -tf '$backup_dir/$archive' >/dev/null && sudo -n chmod 600 '$backup_dir/$archive'"
printf 'tmi x-ui backup copied to tyvi; SHA-256 verified: %s\n' "$actual"
