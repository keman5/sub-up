#!/usr/bin/env python3
import importlib.util
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import time

BASE = Path('/opt/vmi-migration-20261130-tyvi-vmi')


def load(stage):
    spec = importlib.util.spec_from_file_location('migration', stage / 'migrate.py')
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def save(path, data):
    path.write_text(json.dumps(data, indent=2) + '\n')


def prepare(stage):
    assert m.output('hostname') == 'vps-tyvi'
    assert not (stage / 'frozen').exists(), 'Existing activation requires recovery/review'
    original = json.loads((BASE / 'containers.json').read_text())
    current = json.loads(m.output('docker', 'inspect', *m.output('docker', 'ps', '-aq').split()))
    for old in original:
        now = next(c for c in current if c['Name'] == old['Name'])
        assert now['Image'] == old['Image'], 'Source image changed: ' + old['Name']
    paths = {'/etc/x-ui', '/opt/giftdock/shared'}
    for c in current:
        if c['Name'] == '/tyvi-caddy':
            continue
        paths.update(x['Source'] for x in c['Mounts'] if x['RW'])
    save(stage / 'paths.json', sorted(paths))
    save(stage / 'metadata.json', current)


def seed(stage):
    assert m.output('hostname') == 'vmi3802347'
    assert not m.output('docker', 'ps', '-q'), 'Target must be stopped'
    for c in json.loads((stage / 'metadata.json').read_text()):
        if c['Name'] == '/a1-user-sync':
            continue  # systemd recreates this container on every start.
        target = json.loads(m.output('docker', 'inspect', '--type=container', c['Name'].lstrip('/')))[0]
        assert c['Image'] == target['Image'], 'Target image mismatch'
    for path in json.loads((stage / 'paths.json').read_text()):
        destination = stage / 'root' / path.lstrip('/')
        if not destination.exists():
            destination.parent.mkdir(parents=True, exist_ok=True)
            m.run('cp', '-a', '--reflink=auto', str(BASE / 'root' / path.lstrip('/')), str(destination))


def freeze(stage):
    assert m.output('hostname') == 'vps-tyvi'
    assert not (stage / 'frozen').exists()
    m.run('systemd-run', '--quiet', '--unit=vmi-activation-recover', '--on-active=15m',
          '/usr/bin/python3', str(stage / 'activate.py'), 'recover', str(stage))
    (stage / 'frozen').write_text(time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime()))
    m.run('systemctl', 'stop', *m.NATIVE)
    names = [c['Name'].lstrip('/') for c in json.loads((stage / 'metadata.json').read_text())
             if c['State']['Running'] and c['Name'] not in ['/tyvi-caddy', '/a1-user-sync']]
    m.run('docker', 'stop', '-t', '45', *[n for n in names if n not in m.STORES])
    save(stage / 'source-counts.json', m.db_counts())
    m.run('docker', 'stop', '-t', '45', *m.STORES)


def transfer(stage):
    transport = f'ssh -i {stage}/transfer -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile={stage}/known_hosts -o ConnectTimeout=12 -o ServerAliveInterval=15'
    for path in json.loads((stage / 'paths.json').read_text()):
        assert path.startswith(('/opt/', '/etc/x-ui', '/var/lib/docker/volumes/'))
        m.run('rsync', '-az', '--compress-choice=zstd', '--checksum', '--delete', '--numeric-ids',
              '--timeout=120', '-e', transport, path + '/', 'root@77.216.157.56:root' + path + '/')
    for name in ['source-counts.json', 'frozen']:
        m.run('rsync', '-a', '-e', transport, str(stage / name), 'root@77.216.157.56:./')


def apply(stage):
    assert m.output('hostname') == 'vmi3802347'
    assert not m.output('docker', 'ps', '-q')
    for path in json.loads((stage / 'paths.json').read_text()):
        m.run('rsync', '-a', '--delete', '--checksum', str(stage / 'root' / path.lstrip('/')) + '/', path + '/')
    m.run('find', '/opt/giftdock', '-uid', '995', '-exec', 'chown', '-h', 'giftdock', '{}', '+')
    m.run('find', '/opt/giftdock', '-gid', '983', '-exec', 'chgrp', '-h', 'giftdock', '{}', '+')
    m.run('python3', str(stage / 'xui-domain.py'), 'apply', str(stage))


def start(stage):
    m.run('systemctl', 'stop', 'warp-docker-proxy', 'warp-svc')
    m.guard(True)
    (stage / 'guarded').touch()
    m.run('docker', 'start', *m.STORES)
    for name, user in [('sub2api-postgres', 'sub2api'), ('lobehub-postgresql-1', 'postgres')]:
        for _ in range(60):
            if subprocess.call(['docker', 'exec', name, 'pg_isready', '-U', user], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) == 0:
                break
            time.sleep(1)
        else:
            raise RuntimeError(name + ' failed readiness')
    assert m.db_counts() == json.loads((stage / 'source-counts.json').read_text()), 'Final database counts differ'
    apps = [c['Name'].lstrip('/') for c in json.loads((stage / 'metadata.json').read_text())
            if c['State']['Running'] and c['Name'].lstrip('/') not in [*m.STORES, 'a1-user-sync']]
    m.run('docker', 'start', *apps)
    m.run('systemctl', 'daemon-reload')
    for unit in ['giftdock', 'giftdock-backend']:
        if subprocess.call(['systemctl', 'is-failed', '--quiet', unit]) == 0:
            m.run('systemctl', 'reset-failed', unit)
    m.run('systemctl', 'start', *m.NATIVE)
    for port, path in [(8081, '/health'), (8082, '/health'), (8083, '/health'), (3010, '/'),
                       (13210, '/signin'), (18787, '/health'), (19001, '/health')]:
        m.run('curl', '--noproxy', '*', '-fsS', '--retry', '12', '--retry-all-errors', '--retry-delay', '2',
              '--max-time', '5', '-o', '/dev/null', f'http://127.0.0.1:{port}{path}')


def promote(stage):
    assert m.output('hostname') == 'vps-tyvi'
    assert (stage / 'frozen').exists()
    arguments = []
    for port in [3010, 8081, 8082, 8083, 13210, 18787, 18788, 19001, 2096, 15045]:
        arguments += ['-L', f'127.0.0.1:{port}:127.0.0.1:{port}']
    arguments += ['-L', '127.0.0.1:18080:127.0.0.1:80']
    for port in [31982, 31983]:
        arguments += ['-L', f'0.0.0.0:{port}:127.0.0.1:{port}']
    command = f'/usr/bin/ssh -NT -i {stage}/tunnel -o IdentitiesOnly=yes -o BatchMode=yes -o ExitOnForwardFailure=yes -o ServerAliveInterval=10 -o ServerAliveCountMax=3 -o StrictHostKeyChecking=yes -o UserKnownHostsFile={stage}/known_hosts ' + ' '.join(arguments) + ' root@77.216.157.56'
    unit = f'[Unit]\nDescription=Forward legacy tyvi service entrypoints to vmi\nAfter=network-online.target\nWants=network-online.target\n[Service]\nExecStart={command}\nRestart=always\nRestartSec=3\n[Install]\nWantedBy=multi-user.target\n'
    Path('/etc/systemd/system/tyvi-vmi-tunnel.service').write_text(unit)
    m.run('systemctl', 'daemon-reload')
    m.run('systemctl', 'enable', '--now', 'tyvi-vmi-tunnel')
    for port in [8081, 8082, 8083]:
        m.run('curl', '--noproxy', '*', '-fsS', '--retry', '8', '--retry-all-errors', '--retry-delay', '1',
              '--max-time', '6', '-o', '/dev/null', f'http://127.0.0.1:{port}/health')
    file = Path('/opt/tyvi-caddy/Caddyfile')
    text = file.read_text()
    (stage / 'Caddyfile.before').write_text(text)
    text, count = re.subn(r'(?ms)^3x-ui\.upit\.top:443\s*\{.*?^\}',
                         '3x-ui.upit.top:443 {\n    tls internal\n    redir https://tmi.upit.top{uri} permanent\n}', text)
    assert count == 1
    text += '\nhttp://tmi.upit.top {\n    reverse_proxy 127.0.0.1:18080\n}\nhttps://tmi.upit.top {\n    tls internal\n    reverse_proxy 127.0.0.1:18080\n}\n'
    file.write_text(text)
    try:
        m.run('docker', 'exec', 'tyvi-caddy', 'caddy', 'validate', '--config', '/etc/caddy/Caddyfile', stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        m.run('docker', 'exec', 'tyvi-caddy', 'caddy', 'reload', '--config', '/etc/caddy/Caddyfile', stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    except BaseException:
        file.write_text((stage / 'Caddyfile.before').read_text())
        raise
    for domain in ['api.upit.top', 'ap1.upit.top', 'api.3dbooks.top']:
        m.run('curl', '--noproxy', '*', '-kfSs', '--resolve', domain + ':443:127.0.0.1', '--max-time', '10', '-o', '/dev/null', 'https://' + domain + '/health')
    (stage / 'promoted').touch()
    m.run('systemctl', 'stop', 'vmi-activation-recover.timer')
    m.run('systemctl', 'disable', *m.NATIVE)
    for c in json.loads((stage / 'metadata.json').read_text()):
        if c['Name'] not in ['/tyvi-caddy', '/a1-user-sync']:
            m.run('docker', 'update', '--restart=no', c['Name'].lstrip('/'), stdout=subprocess.DEVNULL)


def release(stage):
    for c in json.loads((stage / 'metadata.json').read_text()):
        if c['Name'] != '/a1-user-sync':
            name = c['Name'].lstrip('/')
            m.run('docker', 'update', '--restart=' + (c['HostConfig']['RestartPolicy']['Name'] or 'no'), name, stdout=subprocess.DEVNULL)
    m.run('systemctl', 'enable', *m.NATIVE)
    m.guard(False)
    (stage / 'guarded').unlink(missing_ok=True)
    m.run('systemctl', 'start', 'warp-svc', 'warp-docker-proxy')
    for rule in ['80/tcp', '443/tcp', '443/udp', '31982/tcp', '31983/tcp']:
        m.run('ufw', 'allow', rule)
    m.run('ufw', 'allow', 'from', '172.16.0.0/12', 'to', '172.17.0.1', 'port', '40001', 'proto', 'tcp')
    save(stage / 'activation.json', {'state': 'active', 'dns_changed': False, 'legacy_origin': 'tyvi forwards to vmi',
                                    'panel': 'https://tmi.upit.top/', 'snapshot': (stage / 'frozen').read_text(),
                                    'database_counts_before_start': json.loads((stage / 'source-counts.json').read_text())})


def recover(stage):
    if not (stage / 'frozen').exists() or (stage / 'promoted').exists() or (stage / 'recovered').exists():
        return
    subprocess.run(['systemctl', 'stop', 'tyvi-vmi-tunnel'], stderr=subprocess.DEVNULL)
    file = stage / 'Caddyfile.before'
    if file.exists():
        Path('/opt/tyvi-caddy/Caddyfile').write_text(file.read_text())
        m.run('docker', 'exec', 'tyvi-caddy', 'caddy', 'reload', '--config', '/etc/caddy/Caddyfile', stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    m.run('docker', 'start', *m.STORES)
    names = [c['Name'].lstrip('/') for c in json.loads((stage / 'metadata.json').read_text())
             if c['State']['Running'] and c['Name'].lstrip('/') not in [*m.STORES, 'a1-user-sync', 'tyvi-caddy']]
    m.run('docker', 'start', *names)
    m.run('systemctl', 'start', *m.NATIVE)
    m.run('systemctl', 'stop', 'vmi-activation-recover.timer')
    (stage / 'recovered').touch()


def stop(stage):
    if (stage / 'activation.json').exists():
        return
    m.run('systemctl', 'stop', *m.NATIVE)
    names = m.output('docker', 'ps', '-q').split()
    if names:
        m.run('docker', 'stop', '-t', '45', *names)
    if (stage / 'guarded').exists():
        m.guard(False)
    m.run('systemctl', 'start', 'warp-svc', 'warp-docker-proxy')


if __name__ == '__main__':
    os.umask(0o077)
    stage = Path(sys.argv[2])
    m = load(stage)
    globals()[sys.argv[1]](stage)
