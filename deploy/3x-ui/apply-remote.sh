#!/usr/bin/env bash
set -euo pipefail
stage=$1
panel_sha=$2
core_sha=$3
caddyfile=${4:-/opt/tyvi-caddy/Caddyfile}
old_panel=bb3ba1fa178687665c2c6ede96261ef9fe9680d748f9adbf929d6cd1b4be2b61
old_core=4cca4de3ab8c16b3803a70e9ebe0570d2a72480c716d89aa91603ec568bf0f44
[[ $(sha256sum /usr/local/x-ui/x-ui | cut -d' ' -f1) == "$old_panel" ]]
[[ $(sha256sum /usr/local/x-ui/bin/xray-linux-amd64 | cut -d' ' -f1) == "$old_core" ]]
[[ $(sha256sum "$stage/x-ui" | cut -d' ' -f1) == "$panel_sha" ]]
[[ $(sha256sum "$stage/xray-linux-amd64" | cut -d' ' -f1) == "$core_sha" ]]
[[ $("$stage/x-ui" -v) == 3.12.0 ]]
umask 077
backup=/opt/3x-ui-v312-backup-$(date +%Y%m%d%H%M%S)
mkdir -p "$backup"
cp -p /usr/local/x-ui/x-ui "$backup/x-ui"
cp -p /usr/local/x-ui/bin/xray-linux-amd64 "$backup/xray-linux-amd64"
cp -p /usr/local/x-ui/bin/config.json "$backup/xray-config.json"
cp -p "$caddyfile" "$backup/Caddyfile"
python3 "$stage/runtime-state.py" before "$backup"
python3 - "$stage/original.json" "$backup/before.json" <<'PY'
import json, sys
a, b = [json.load(open(p))['tables'] for p in sys.argv[1:]]
assert a == b, 'Business configuration changed since rehearsal; do not deploy'
print('Live business configuration matches the rehearsal')
PY
cd /usr/local/x-ui
XRAY_LOCATION_ASSET=/usr/local/x-ui/bin "$stage/xray-linux-amd64" run -test -config "$stage/xray-config.json" > "$stage/new-core-check.log" 2>&1
grep -q 'Configuration OK' "$stage/new-core-check.log"
XRAY_LOCATION_ASSET=/usr/local/x-ui/bin ./bin/xray-linux-amd64 run -test -config "$stage/xray-config.json" > "$stage/old-core-check.log" 2>&1
grep -q 'Configuration OK' "$stage/old-core-check.log"
mkdir -p "$stage/rollback/state" "$stage/rollback/bin"
cp "$stage/migrated.db" "$stage/rollback/x-ui.db"
cp "$stage/expected.json" "$stage/rollback/state/before.json"
XUI_DB_TYPE=sqlite XUI_DB_FOLDER="$stage/rollback" XUI_BIN_FOLDER="$stage/rollback/bin" \
  /usr/local/x-ui/x-ui setting -getListen > "$stage/rollback/check.log" 2>&1
XUI_VERIFY_DB="$stage/rollback/x-ui.db" python3 "$stage/runtime-state.py" after "$stage/rollback/state"
echo 'Old panel reads the migrated copy without changing business data'
applied=0
rollback() {
  result=$?
  if [[ $result != 0 && $applied == 1 ]]; then
    install -m 755 "$backup/x-ui" /usr/local/x-ui/x-ui.rollback
    mv -f /usr/local/x-ui/x-ui.rollback /usr/local/x-ui/x-ui
    install -m 755 "$backup/xray-linux-amd64" /usr/local/x-ui/bin/xray-linux-amd64.rollback
    mv -f /usr/local/x-ui/bin/xray-linux-amd64.rollback /usr/local/x-ui/bin/xray-linux-amd64
    systemctl restart x-ui
    echo "Rolled back binaries; retained live database. Backup: $backup" >&2
  fi
  exit "$result"
}
trap rollback EXIT
install -m 755 "$stage/x-ui" /usr/local/x-ui/x-ui.next
install -m 755 "$stage/xray-linux-amd64" /usr/local/x-ui/bin/xray-linux-amd64.next
applied=1
mv -f /usr/local/x-ui/x-ui.next /usr/local/x-ui/x-ui
mv -f /usr/local/x-ui/bin/xray-linux-amd64.next /usr/local/x-ui/bin/xray-linux-amd64
systemctl restart x-ui
readarray -t web < <(python3 - <<'PY'
import sqlite3
c=sqlite3.connect('file:/etc/x-ui/x-ui.db?mode=ro',uri=True)
for key in ('webPort','webBasePath'):
    print(c.execute('select value from settings where key=?',(key,)).fetchone()[0])
PY
)
healthy=0
for attempt in $(seq 1 30); do
  if systemctl is-active --quiet x-ui && curl -fsS --max-time 3 "http://127.0.0.1:${web[0]}${web[1]}" -o /dev/null; then
    healthy=1
    break
  fi
  sleep 1
done
[[ $healthy == 1 ]]
mkdir -p "$backup/expected"
cp "$stage/expected.json" "$backup/expected/before.json"
python3 "$stage/runtime-state.py" after "$backup/expected" > "$backup/verification.json"
python3 - "$backup/before.json" <<'PY'
import json, sys
from pathlib import Path
before=json.load(open(sys.argv[1]))
ports=set()
for proto in ('tcp','tcp6','udp','udp6'):
    for line in Path('/proc/net',proto).read_text().splitlines()[1:]:
        parts=line.split()
        if proto.startswith('udp') or parts[3]=='0A':
            ports.add(int(parts[1].rsplit(':',1)[1],16))
assert set(before['listening_enabled_ports']) <= ports, 'Inbound listener missing'
print('All previously active inbound ports are listening')
PY
[[ $(/usr/local/x-ui/x-ui -v) == 3.12.0 ]]
systemctl show x-ui -p ActiveState -p SubState -p NRestarts
/usr/local/x-ui/x-ui -v
/usr/local/x-ui/bin/xray-linux-amd64 version | head -1
printf '%s\n' "$backup" > "$stage/backup-path.txt"
cat "$backup/verification.json"
printf 'Backup: %s\n' "$backup"
trap - EXIT
