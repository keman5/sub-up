#!/usr/bin/env python3
"""Random sync revisions may differ; changing a quota must still fail verification."""
import os
from pathlib import Path
import sqlite3
import subprocess
import sys
import tempfile

with tempfile.TemporaryDirectory() as temp:
    folder = Path(temp)
    database = folder / 'fixture.db'
    db = sqlite3.connect(database)
    db.executescript("""
        CREATE TABLE settings (key TEXT, value TEXT);
        INSERT INTO settings VALUES ('webBasePath','/test/'),('secret','old');
        CREATE TABLE inbounds (id INTEGER, port INTEGER, enable INTEGER, node_id INTEGER, snapshot_revision TEXT);
        INSERT INTO inbounds VALUES (1,31982,1,0,'first');
        CREATE TABLE clients (id INTEGER, total_gb INTEGER, snapshot_revision TEXT);
        INSERT INTO clients VALUES (1,100,'first');
    """)
    db.commit()
    script = Path(__file__).with_name('runtime-state.py')
    env = dict(os.environ, XUI_VERIFY_DB=str(database))

    def check(phase):
        return subprocess.run([sys.executable, str(script), phase, str(folder / 'state')], env=env, capture_output=True, text=True)

    assert check('before').returncode == 0
    db.executescript("""
        UPDATE settings SET value='rotated' WHERE key='secret';
        UPDATE clients SET snapshot_revision='random-client';
        UPDATE inbounds SET snapshot_revision='random-inbound';
    """)
    db.commit()
    assert check('after').returncode == 0, 'Random runtime values should not change business data'
    db.execute('UPDATE clients SET total_gb=101')
    db.commit()
    changed = check('after')
    assert changed.returncode != 0 and 'clients' in changed.stdout, 'A quota change must fail'
    db.close()
print('PASS: random revisions ignored; quota changes detected')
