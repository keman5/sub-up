#!/usr/bin/env python3
"""Configure the new machine's panel and subscription origins, preserving client secrets."""
import base64
import hashlib
import http.client
import importlib.util
import json
import os
from pathlib import Path
import re
import shutil
import sqlite3
import subprocess
import sys
import time
from urllib.parse import quote, urlsplit

DOMAIN = 'tmi.upit.top'
ORIGIN = 'https://' + DOMAIN
ADDRESS = '77.216.157.56'
DB = Path('/etc/x-ui/x-ui.db')
CADDY = Path('/opt/tyvi-caddy/Caddyfile')


def run(*args, **kwargs):
    return subprocess.run(args, check=True, **kwargs)


def settings_changes(settings):
    changes = {'webDomain': DOMAIN, 'subDomain': DOMAIN}
    for uri, path in [('subURI', 'subPath'), ('subJsonURI', 'subJsonPath'), ('subClashURI', 'subClashPath')]:
        value = settings[path]
        assert re.fullmatch(r'/[A-Za-z0-9_-]+/', value), 'Unexpected subscription path'
        changes[uri] = ORIGIN + value
    return changes


def caddy_config(text, settings):
    base = settings['webBasePath']
    assert re.fullmatch(r'/[A-Za-z0-9_-]+/', base), 'Unexpected panel path'
    paths = ' '.join(settings[k] + '*' for k in ['subPath', 'subJsonPath', 'subClashPath'])
    body = (f'    redir / {base} temporary\n'
             f'    @xui_subscription path {paths}\n'
             f'    handle @xui_subscription {{\n        reverse_proxy 127.0.0.1:{int(settings["subPort"])}\n    }}\n'
             f'    handle {{\n        reverse_proxy 127.0.0.1:{int(settings["webPort"])}\n    }}\n'
             '}')
    remaining, count = re.subn(r'(?m)^(?:3x-ui\.upit\.top:443|https?://tmi\.upit\.top)\s*\{.*?^\}',
                               '', text, flags=re.S)
    assert count in (1, 2), 'Expected one existing panel host or both tmi hosts'
    # Cloudflare terminates public TLS; use the existing zone's Full origin TLS policy.
    return remaining.rstrip() + '\n\n' + f'http://{DOMAIN} {{\n' + body + '\n\n' + f'https://{DOMAIN} {{\n    tls internal\n' + body + '\n'


def live(stage):
    with sqlite3.connect('file:' + str(DB) + '?mode=ro', uri=True) as connection:
        settings = dict(connection.execute('select key,value from settings'))
    original = CADDY.read_text()
    candidate = stage / 'xui-domain-live.Caddyfile'
    candidate.write_text(caddy_config(original, settings))
    image = json.loads(subprocess.check_output(['docker', 'inspect', 'tyvi-caddy']))[0]['Image']
    run('docker', 'run', '--rm', '--network', 'none', '--entrypoint', 'caddy',
        '-v', str(candidate) + ':/etc/caddy/Caddyfile:ro', image,
        'validate', '--config', '/etc/caddy/Caddyfile', stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    shutil.copy2(CADDY, stage / 'Caddyfile.before-live-tls')
    try:
        CADDY.write_text(candidate.read_text())
        run('docker', 'exec', 'tyvi-caddy', 'caddy', 'reload', '--config', '/etc/caddy/Caddyfile', stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    except BaseException:
        CADDY.write_text(original)
        run('docker', 'exec', 'tyvi-caddy', 'caddy', 'reload', '--config', '/etc/caddy/Caddyfile', stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        raise


def client_state(connection):
    result = {}
    for table in ['users', 'clients', 'client_inbounds', 'client_external_links', 'client_traffics', 'client_global_traffics']:
        # Fetching a subscription updates its access timestamp, not its account or traffic limits.
        cols = [r[1] for r in connection.execute('pragma table_info(' + table + ')') if r[1] not in {'snapshot_revision', 'last_sub_fetch'}]
        rows = list(connection.execute('select ' + ','.join('"' + x + '"' for x in cols) + ' from ' + table))
        result[table] = hashlib.sha256(json.dumps(sorted(rows), default=str).encode()).hexdigest()
    return result


def apply(stage):
    assert subprocess.check_output(['hostname'], text=True).strip() == 'vmi3802347'
    assert subprocess.call(['systemctl', 'is-active', '--quiet', 'x-ui']) != 0, 'Stop x-ui before editing'
    container = json.loads(subprocess.check_output(['docker', 'inspect', 'tyvi-caddy']))[0]
    assert not container['State']['Running'], 'Stop Caddy before editing'
    backup = stage / 'xui-domain-before'
    backup.mkdir(mode=0o700, exist_ok=True)
    with sqlite3.connect(DB) as connection:
        settings = dict(connection.execute('select key,value from settings'))
        before = client_state(connection)
        original_caddy = CADDY.read_text()
        updated_caddy = caddy_config(original_caddy, settings)
        if not (backup / 'x-ui.db').exists():
            with sqlite3.connect(backup / 'x-ui.db') as destination:
                connection.backup(destination)
            shutil.copy2(CADDY, backup / 'Caddyfile')
        candidate = stage / 'xui-domain.Caddyfile'
        candidate.write_text(updated_caddy)
        run('docker', 'run', '--rm', '--network', 'none', '--entrypoint', 'caddy',
            '-v', str(candidate) + ':/etc/caddy/Caddyfile:ro', container['Image'],
            'validate', '--config', '/etc/caddy/Caddyfile', stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        try:
            with connection:
                for key, value in settings_changes(settings).items():
                    assert connection.execute('select count(*) from settings where key=?', (key,)).fetchone()[0] == 1
                    connection.execute('update settings set value=? where key=? and value<>?', (value, key, value))
                connection.execute("update inbounds set share_addr_strategy='custom',share_addr=? where coalesce(node_id,0)=0 and (coalesce(share_addr_strategy,'')<>'custom' or coalesce(share_addr,'')<>?)", (ADDRESS, ADDRESS))
                assert client_state(connection) == before, 'Client identities, accounts, traffic or associations changed'
                assert connection.execute('pragma integrity_check').fetchone()[0] == 'ok'
                temporary = CADDY.with_name('Caddyfile.tmi-new')
                temporary.write_text(updated_caddy)
                os.chmod(temporary, CADDY.stat().st_mode & 0o777)
                temporary.replace(CADDY)
        except BaseException:
            CADDY.write_text(original_caddy)
            raise
    print(json.dumps({'configured': ORIGIN, 'node_address': ADDRESS, 'client_data_preserved': True}))


def request(path, user_agent='migration-check', port=80):
    connection = http.client.HTTPConnection('127.0.0.1', port, timeout=12)
    connection.request('GET', path, headers={'Host': DOMAIN, 'User-Agent': user_agent})
    response = connection.getresponse()
    result = response.status, dict(response.getheaders()), response.read()
    connection.close()
    return result


def verify(stage):
    spec = importlib.util.spec_from_file_location('migration', stage / 'migrate.py')
    migration = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(migration)
    assert not subprocess.check_output(['docker', 'ps', '-q'], text=True).strip(), 'Target must remain in standby'
    with sqlite3.connect(DB) as connection:
        settings = dict(connection.execute('select key,value from settings'))
        before = client_state(connection)
        subscribers = list(connection.execute("select c.sub_id,max(case when i.exclude_from_sub=0 then 1 else 0 end) from clients c join client_inbounds ci on ci.client_id=c.id join inbounds i on i.id=ci.inbound_id where c.enable=1 and i.enable=1 and c.sub_id<>'' group by c.sub_id"))
    report = {'panel_origin': ORIGIN, 'node_address': ADDRESS, 'dns_changed': False, 'clients_unchanged': True}
    run('systemctl', 'stop', 'warp-docker-proxy', 'warp-svc')
    migration.guard(True)
    try:
        run('systemctl', 'start', 'x-ui')
        run('docker', 'start', 'tyvi-caddy', stdout=subprocess.DEVNULL)
        for attempt in range(30):
            try:
                if request(settings['webBasePath'])[0] == 200:
                    break
            except (OSError, http.client.HTTPException):
                pass
            time.sleep(0.5)
        else:
            raise AssertionError('Panel login did not become ready')
        code, headers, body = request('/')
        assert code in (302, 307) and headers.get('Location') == settings['webBasePath'], 'Panel root redirect failed'
        assert b'<html' in request(settings['webBasePath'])[2].lower()
        total_links = 0
        hidden_subscribers = 0
        for subscriber, published in subscribers:
            path_id = quote(subscriber, safe='')
            code, _, body = request(settings['subPath'] + path_id, 'v2rayNG/1.8.5')
            if not published:
                assert code == 404, 'Hidden-only subscription unexpectedly publishes nodes'
                assert request(settings['subClashPath'] + path_id + '?view=raw', 'clash.meta')[0] == 404
                hidden_subscribers += 1
                continue
            assert code == 200, f'Standard subscription returned HTTP {code}'
            decoded = base64.b64decode(body).decode()
            links = [urlsplit(line) for line in decoded.splitlines() if '://' in line]
            assert links and all(link.hostname == ADDRESS for link in links), 'Standard subscription contains an old node address'
            code, headers, body = request(settings['subClashPath'] + path_id + '?view=raw', 'clash.meta')
            assert code == 200 and 'application/yaml' in headers.get('Content-Type', ''), 'Clash subscription unavailable'
            servers = re.findall(r'(?m)^\s*server:\s*[\'\"]?([^\'\"\s]+)', body.decode())
            assert servers and all(server == ADDRESS for server in servers), 'Clash subscription contains an old node address'
            total_links += len(links)
        with sqlite3.connect(DB) as connection:
            assert client_state(connection) == before, 'Verification altered client business data'
        run('/usr/local/x-ui/bin/xray-linux-amd64', 'run', '-test', '-config', '/usr/local/x-ui/bin/config.json', stdout=subprocess.DEVNULL)
        report.update({'root_redirect': True, 'panel_login': True, 'standard_and_clash_subscribers_checked': len(subscribers) - hidden_subscribers,
                       'hidden_only_subscribers_preserved': hidden_subscribers,
                       'node_links_checked': total_links, 'json_subscription_enabled': settings['subJsonEnable'] == 'true',
                       'all_subscription_origins_correct': all(settings[k].startswith(ORIGIN + '/') for k in ['subURI', 'subJsonURI', 'subClashURI'])})
    finally:
        run('systemctl', 'stop', 'x-ui')
        run('docker', 'stop', '-t', '15', 'tyvi-caddy', stdout=subprocess.DEVNULL)
        migration.guard(False)
        run('systemctl', 'start', 'warp-svc', 'warp-docker-proxy')
    report['state'] = 'verified_standby'
    (stage / 'xui-domain-verification.json').write_text(json.dumps(report, indent=2) + '\n')
    print(json.dumps(report))


def selfcheck():
    settings = {'subPath': '/standard/', 'subJsonPath': '/json/', 'subClashPath': '/clash/',
                'webBasePath': '/panel/', 'subPort': '2096', 'webPort': '15045'}
    text = 'other.example {\n    respond "ok"\n}\n3x-ui.upit.top:443 {\n    tls internal\n}\n'
    result = caddy_config(text, settings)
    assert result.startswith('other.example {\n    respond "ok"\n}\n')
    assert 'http://tmi.upit.top {' in result and '/standard/* /json/* /clash/*' in result
    assert caddy_config(result, settings) == result
    assert 'https://tmi.upit.top {' in result
    assert settings_changes(settings)['subClashURI'] == 'https://tmi.upit.top/clash/'
    print('Domain configuration selfcheck passed')


if __name__ == '__main__':
    os.umask(0o077)
    if sys.argv[1] == 'selfcheck':
        selfcheck()
    else:
        globals()[sys.argv[1]](Path(sys.argv[2]))
