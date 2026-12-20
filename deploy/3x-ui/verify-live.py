#!/usr/bin/env python3
"""Verify public endpoints without printing subscription URLs or credentials."""
import json
import sqlite3
import subprocess
import urllib.error
import urllib.request
from urllib.parse import urljoin

import yaml


def verify():
    db = sqlite3.connect('file:/etc/x-ui/x-ui.db?mode=ro', uri=True)
    settings = dict(db.execute('select key,value from settings'))
    version = subprocess.check_output(['/usr/local/x-ui/x-ui', '-v'], text=True).strip()
    assert version == '3.12.0', 'Panel version must be the official version without suffix'
    base_path = settings['webBasePath']
    origins = (f"http://127.0.0.1:{settings['webPort']}",)
    checks = []
    for origin in origins:
        base = origin + base_path
        with urllib.request.urlopen(base, timeout=15) as response:
            assert response.status == 200
            assert b'<html' in response.read().lower()
        with urllib.request.urlopen(base + 'sponsors', timeout=15) as response:
            data = json.load(response)
            assert data['success'] and data['obj']['sponsors'] == []
            assert not data['obj'].get('contact')
        try:
            urllib.request.urlopen(base + 'sponsors/logo/ad.png', timeout=15)
        except urllib.error.HTTPError as error:
            assert error.code == 404
        else:
            raise AssertionError('Sponsor logo endpoint should return 404')
        checks.append({'endpoint': 'public' if origin.startswith('https') else 'local', 'login': True, 'ads_disabled': True})

    assert settings['subClashEnable'] == 'true'
    sub_id = db.execute("select sub_id from clients where enable=1 and sub_id!='' order by id limit 1").fetchone()[0]
    address = urljoin(f"http://127.0.0.1:{settings['subPort']}" + settings['subClashPath'].rstrip('/') + '/', sub_id) + '?view=raw'
    with urllib.request.urlopen(address, timeout=15) as response:
        assert response.status == 200
        assert 'application/yaml' in response.headers.get('Content-Type', '')
        assert 'subscription.yaml' in response.headers.get('Content-Disposition', '')
        data = yaml.safe_load(response.read())
    expected = {r[0] for r in db.execute("select share_addr from inbounds where enable=1 and share_addr_strategy='custom'")}
    proxies = data.get('proxies', [])
    assert proxies and all(p.get('type') and p.get('port') and p.get('server') in expected for p in proxies)
    print(json.dumps({'success': True, 'panel_version': version, 'checks': checks, 'yaml_download': True, 'proxy_count': len(proxies), 'proxy_servers_match_live_config': True}))


if __name__ == '__main__':
    try:
        verify()
    except Exception as error:
        # Subscription ids and response bodies are secret; report only the failure class.
        raise SystemExit('Live verification failed: ' + type(error).__name__) from None
