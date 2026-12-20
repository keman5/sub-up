#!/usr/bin/env python3
"""Publish the single hidden inbound belonging to the reported client."""
import json
from pathlib import Path
import sqlite3
import subprocess
import sys

stage = Path(sys.argv[1])
sid = sys.argv[2]
db = Path('/etc/x-ui/x-ui.db')
assert subprocess.check_output(['hostname'], text=True).strip() == 'vmi3802347'
subprocess.run(['systemctl', 'stop', 'x-ui'], check=True)
try:
    with sqlite3.connect(db) as connection:
        client = connection.execute('select id,enable from clients where sub_id=?', (sid,)).fetchall()
        assert len(client) == 1 and client[0][1] == 1, 'Expected one enabled client'
        client_id = client[0][0]
        inbounds = connection.execute('select i.id,i.port,i.enable,i.exclude_from_sub from inbounds i join client_inbounds ci on ci.inbound_id=i.id where ci.client_id=?', (client_id,)).fetchall()
        assert len(inbounds) == 1 and inbounds[0][1:3] == (31983, 1)
        inbound_id = inbounds[0][0]
        associated = connection.execute('select client_id from client_inbounds where inbound_id=?', (inbound_id,)).fetchall()
        assert associated == [(client_id,)], 'Publishing must not affect other clients'
        before = list(connection.execute('select * from clients'))
        backup = stage / 'x-ui.before-publish.db'
        if not backup.exists():
            with sqlite3.connect(backup) as destination:
                connection.backup(destination)
        with connection:
            connection.execute('update inbounds set exclude_from_sub=0 where id=?', (inbound_id,))
            assert list(connection.execute('select * from clients')) == before
            assert connection.execute('pragma integrity_check').fetchone()[0] == 'ok'
finally:
    subprocess.run(['systemctl', 'start', 'x-ui'], check=True)
print(json.dumps({'client_id': client_id, 'port': 31983, 'published_in_subscription': True, 'client_credentials_and_quotas_unchanged': True}))
