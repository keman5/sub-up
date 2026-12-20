#!/usr/bin/env python3
"""Run the retired tyvi proxy on isolated ports, with automatic expiry."""
import copy
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
from urllib.parse import urlencode

PORTS = {31982: 31984, 31983: 31985}
UNIT = 'tyvi-benchmark-xray'
TIMER = 'tyvi-benchmark-cleanup'
XRAY = '/usr/local/x-ui/bin/xray-linux-amd64'


def ws_query(settings):
    headers = {k.lower(): v for k, v in settings.get('headers', {}).items()}
    return {'path': settings.get('path', '/'), 'host': settings.get('host') or headers.get('host', '')}


def isolated(original):
    result = copy.deepcopy(original)
    result['inbounds'] = [i for i in result['inbounds'] if i.get('port') in PORTS]
    assert len(result['inbounds']) == 2
    for inbound in result['inbounds']:
        inbound['port'] = PORTS[inbound['port']]
        inbound['listen'] = '0.0.0.0'
    for key in ['api', 'stats', 'metrics']:
        result.pop(key, None)
    result['routing']['rules'] = [r for r in result['routing']['rules'] if 'api' not in r.get('inboundTag', [])]
    result['log'] = {'loglevel': 'none'}
    return result


def cleanup(stage):
    if not (stage / 'prepared').exists() or (stage / 'cleaned').exists():
        return
    subprocess.run(['systemctl', 'stop', UNIT], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    for port in PORTS.values():
        subprocess.run(['ufw', '--force', 'delete', 'allow', str(port) + '/tcp'], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    (stage / 'xray.json').unlink(missing_ok=True)
    subprocess.run(['systemctl', 'stop', TIMER + '.timer'], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    (stage / 'cleaned').touch()


def setup(stage):
    assert subprocess.check_output(['hostname'], text=True).strip() == 'vps-tyvi'
    assert not (stage / 'prepared').exists()
    rules = subprocess.check_output(['ufw', 'status'], text=True)
    for port in PORTS.values():
        assert str(port) not in rules, 'Test port already has firewall rules'
        with socket.socket() as test:
            test.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            test.bind(('0.0.0.0', port))
    original = json.loads(Path('/usr/local/x-ui/bin/config.json').read_text())
    config = isolated(original)
    (stage / 'xray.json').write_text(json.dumps(config))
    check = subprocess.run([XRAY, 'run', '-test', '-config', str(stage / 'xray.json')], cwd='/usr/local/x-ui/bin', capture_output=True)
    assert check.returncode == 0, 'Isolated Xray configuration validation failed'
    links = []
    for inbound in config['inbounds']:
        user = inbound['settings']['clients'][0]
        stream = inbound['streamSettings']
        q = {'type': stream['network'], 'security': stream.get('security', 'none'), 'encryption': 'none', 'flow': user.get('flow', '')}
        if q['security'] == 'reality':
            r = stream['realitySettings']
            derived = subprocess.check_output([XRAY, 'x25519', '-i', r['privateKey']], text=True)
            public = next(line.split(':', 1)[1].strip() for line in derived.splitlines() if line.startswith(('Password (PublicKey):', 'PublicKey:', 'Public key:')))
            q.update({'sni': r['serverNames'][0], 'pbk': public, 'sid': r['shortIds'][0], 'fp': 'chrome', 'spx': '/'})
        else:
            assert stream['network'] == 'ws'
            q.update(ws_query(stream['wsSettings']))
        links.append('vless://' + user['id'] + '@38.247.128.121:' + str(inbound['port']) + '?' + urlencode(q))
    (stage / 'prepared').touch()
    subprocess.run(['systemd-run', '--quiet', '--unit=' + TIMER, '--on-active=12m', '/usr/bin/python3', str(stage / 'remote.py'), 'cleanup', str(stage)], check=True)
    try:
        for port in PORTS.values():
            subprocess.run(['ufw', 'allow', str(port) + '/tcp', 'comment', 'temporary tyvi proxy benchmark'], check=True, stdout=subprocess.DEVNULL)
        subprocess.run(['systemd-run', '--quiet', '--unit=' + UNIT, '--property=RuntimeMaxSec=720', '--property=WorkingDirectory=/usr/local/x-ui/bin', XRAY, 'run', '-config', str(stage / 'xray.json')], check=True)
        print(json.dumps(links))  # Captured privately by the local runner, never logged.
    except BaseException:
        cleanup(stage)
        raise


if __name__ == '__main__':
    os.umask(0o077)
    if sys.argv[1] == 'selfcheck':
        fixture = {'inbounds': [{'port': p} for p in [62789, 31982, 31983]], 'routing': {'rules': [{'inboundTag': ['api']}, {'outboundTag': 'direct'}]}, 'api': {}, 'metrics': {}}
        result = isolated(fixture)
        assert [i['port'] for i in result['inbounds']] == [31984, 31985]
        assert len(result['routing']['rules']) == 1 and 'api' not in result and 'metrics' not in result
        assert fixture['inbounds'][1]['port'] == 31982 and len(fixture['routing']['rules']) == 2
        assert ws_query({'headers': {'host': 'example.com'}})['host'] == 'example.com'
        assert ws_query({'headers': {'Host': 'example.com'}})['host'] == 'example.com'
        assert ws_query({}) == {'path': '/', 'host': ''}
    else:
        globals()[sys.argv[1]](Path(sys.argv[2]))
