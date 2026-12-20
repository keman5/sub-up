#!/usr/bin/env python3
"""Back up live SQLite and compare business data without printing secrets."""
import hashlib
import json
import os
from pathlib import Path
import sqlite3
import sys

phase, folder = sys.argv[1], Path(sys.argv[2])
os.umask(0o077)
folder.mkdir(parents=True, exist_ok=True)
copy_path = os.environ.get('XUI_VERIFY_DB')
options = '?mode=ro&immutable=1' if copy_path else '?mode=ro'
db = sqlite3.connect('file:' + (copy_path or '/etc/x-ui/x-ui.db') + options, uri=True)
baseline = json.loads((folder / 'before.json').read_text()) if phase == 'after' else None
if phase == 'before':
    backup = sqlite3.connect(folder / 'before.db')
    db.backup(backup)
    backup.close()

tables = ('users', 'inbounds', 'clients', 'client_inbounds', 'client_hwids',
          'client_external_links', 'client_groups', 'inbound_fallbacks', 'hosts',
          'outbound_subscriptions', 'sub_balancers', 'api_tokens', 'settings', 'nodes', 'host_tombstones')
volatile = {'up', 'down', 'updated_at', 'last_traffic_reset_time', 'last_used_at', 'snapshot_revision'}
state = {'tables': {}, 'added_columns': {}}
for table in tables:
    columns = [r[1] for r in db.execute(f'PRAGMA table_info("{table}")') if r[1] not in volatile]
    if not columns:
        continue
    added = []
    if baseline and table in baseline['tables']:
        previous = baseline['tables'][table]['columns']
        added = sorted(set(columns) - set(previous))
        if not set(previous) <= set(columns):
            raise SystemExit('Missing baseline columns in ' + table)
        columns = previous
    if added:
        state['added_columns'][table] = added
    selected = ','.join(f'"{c}"' for c in columns)
    # 3.12 rotates the session secret once; its random value is not business configuration.
    where = " WHERE key != 'secret'" if table == 'settings' else ''
    rows = sorted(json.dumps(list(row), ensure_ascii=True, default=str)
                  for row in db.execute(f'SELECT {selected} FROM "{table}"{where}'))
    state['tables'][table] = {'columns': columns, 'count': len(rows), 'sha256': hashlib.sha256('\n'.join(rows).encode()).hexdigest()}
state['base_path'] = db.execute('SELECT value FROM settings WHERE key=?', ('webBasePath',)).fetchone()[0]
state['enabled_ports'] = sorted(r[0] for r in db.execute('SELECT port FROM inbounds WHERE enable=1 AND (node_id IS NULL OR node_id=0)'))
listening = set()
for proto in ('tcp', 'tcp6', 'udp', 'udp6'):
    if not Path('/proc/net', proto).exists():
        continue
    for line in Path('/proc/net', proto).read_text().splitlines()[1:]:
        parts = line.split()
        if proto.startswith('udp') or parts[3] == '0A':
            listening.add(int(parts[1].rsplit(':', 1)[1], 16))
state['listening_enabled_ports'] = sorted(set(state['enabled_ports']) & listening)
(folder / f'{phase}.json').write_text(json.dumps(state, indent=2) + '\n')
if phase == 'after':
    before = baseline
    differences = [name for name, value in before['tables'].items() if state['tables'].get(name) != value]
    missing = sorted(set(before['listening_enabled_ports']) - listening)
    print(json.dumps({'business_tables_changed': differences, 'missing_inbound_ports': missing, 'added_columns': state['added_columns']}))
    if differences or missing:
        sys.exit(1)
else:
    print(json.dumps({'backed_up': True, 'counts': {k: v['count'] for k, v in state['tables'].items()},
                      'listening_enabled_ports': state['listening_enabled_ports']}))
