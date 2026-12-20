#!/usr/bin/env python3
"""Cold-copy existing service artifacts; leave the destination stopped before DNS cutover."""
import copy
import hashlib
import http.client
import json
import os
from pathlib import Path
import signal
import socket
import sqlite3
import subprocess
import sys
import time
import urllib.parse

NATIVE = ['a1-user-sync', 'giftdock', 'giftdock-backend', 'x-ui']
STORES = ['sub2api-postgres', 'sub2api-redis', 'lobehub-postgresql-1',
          'lobehub-redis-1', 'lobehub-rustfs-1', 'giftdock-redis']


def run(*args, **kwargs):
    return subprocess.run(args, check=True, text=True, **kwargs)


def output(*args):
    return subprocess.check_output(args, text=True).strip()


def dump(path, data):
    Path(path).write_text(json.dumps(data, indent=2) + '\n')
    os.chmod(path, 0o600)


class Docker(http.client.HTTPConnection):
    def __init__(self):
        super().__init__('localhost', timeout=180)

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.connect('/var/run/docker.sock')


def api(method, path, body=None):
    connection = Docker()
    connection.request(method, '/v1.51' + path, json.dumps(body) if body is not None else None,
                       {'Content-Type': 'application/json'})
    response = connection.getresponse()
    data = response.read()
    connection.close()
    if response.status >= 300:
        # Docker errors can contain configuration values; keep them in the private stage log.
        raise RuntimeError(f'Docker {method} {path.split("?")[0]}: HTTP {response.status}: {data.decode()}')
    return json.loads(data) if data else None


def container_payload(container):
    config = copy.deepcopy(container['Config'])
    config['Image'] = container['Image']
    if config.get('Hostname') == container['Id'][:12]:
        config.pop('Hostname')
    host = copy.deepcopy(container['HostConfig'])
    host['RestartPolicy'] = {'Name': 'no', 'MaximumRetryCount': 0}
    host['AutoRemove'] = False
    # Rebind anonymous volumes by name too, rather than silently creating empty replacements.
    binds = host.get('Binds') or []
    destinations = {b.split(':')[1] for b in binds}
    destinations.update(m['Target'] for m in host.get('Mounts') or [])
    for mount in container['Mounts']:
        if mount['Type'] == 'volume' and mount['Destination'] not in destinations:
            binds.append(f"{mount['Name']}:{mount['Destination']}:{'rw' if mount['RW'] else 'ro'}")
    host['Binds'] = binds
    config['HostConfig'] = host
    endpoints = {}
    for name, network in container['NetworkSettings']['Networks'].items():
        if name in ('host', 'none', 'bridge'):
            continue
        endpoint = {'Aliases': network.get('Aliases') or []}
        if network.get('IPAddress'):
            endpoint['IPAMConfig'] = {'IPv4Address': network['IPAddress']}
        endpoints[name] = endpoint
    config['NetworkingConfig'] = {'EndpointsConfig': endpoints}
    return config


def db_counts():
    result = {}
    for db in ('sub2api', 'sub2api_ap1', 'sub2api_3dbooks'):
        sql = "select json_build_object('users',(select count(*) from users),'keys',(select count(*) from api_keys),'accounts',(select count(*) from accounts),'orders',(select count(*) from payment_orders),'usage',(select count(*) from usage_logs),'max_usage_id',(select max(id) from usage_logs))"
        result[db] = json.loads(output('docker', 'exec', 'sub2api-postgres', 'psql', '-X', '-v',
                                      'ON_ERROR_STOP=1', '-U', 'sub2api', '-d', db, '-Atc', sql))
    sql = "select json_build_object('users',(select count(*) from users),'messages',(select count(*) from messages),'files',(select count(*) from files),'topics',(select count(*) from topics))"
    result['lobehub'] = json.loads(output('docker', 'exec', 'lobehub-postgresql-1', 'psql', '-X',
                                        '-v', 'ON_ERROR_STOP=1', '-U', 'postgres', '-d', 'lobechat', '-Atc', sql))
    return result


def copy_path(source, root):
    if os.path.lexists(source):
        run('cp', '-a', '--reflink=auto', '--parents', source, str(root))


def snapshot(stage):
    assert not (stage / 'snapshot.complete').exists(), 'Snapshot already exists; reuse it or use a new tag'
    assert output('hostname') == 'vps-tyvi'
    containers = json.loads(output('docker', 'inspect', *output('docker', 'ps', '-aq').split()))
    names = [c['Name'].lstrip('/') for c in containers if c['State']['Running']]
    native = [s for s in NATIVE if subprocess.call(['systemctl', 'is-active', '--quiet', s]) == 0]
    root = stage / 'root'
    root.mkdir(mode=0o700)
    dump(stage / 'containers.json', containers)
    dump(stage / 'images.json', json.loads(output('docker', 'image', 'inspect',
                                                  *sorted({c['Image'] for c in containers}))))
    networks = json.loads(output('docker', 'network', 'inspect', *output('docker', 'network', 'ls', '-q').split()))
    dump(stage / 'networks.json', networks)
    volume_names = sorted({m['Name'] for c in containers for m in c['Mounts'] if m['Type'] == 'volume'})
    dump(stage / 'volumes.json', json.loads(output('docker', 'volume', 'inspect', *volume_names)))
    dump(stage / 'source-running.json', {'containers': names, 'native': native})
    immutable = ['/opt/tyvi-caddy', '/opt/a1-user-sync', '/opt/a1-sync-release',
                 '/opt/sub2api-retired', '/opt/3x-ui-customizations', '/usr/local/x-ui',
                 '/usr/bin/x-ui', '/etc/default/x-ui', '/opt/giftdock/runtime']
    current = os.readlink('/opt/giftdock/current')
    release = os.path.realpath('/opt/giftdock/current')
    immutable += [release]
    for path in immutable:
        copy_path(path, root)
    current_copy = root / 'opt/giftdock/current'
    current_copy.symlink_to(current)
    for path in Path('/opt/lobehub').iterdir():
        if not path.is_dir():
            copy_path(str(path), root)
    for name in [*NATIVE, 'warp-docker-proxy']:
        copy_path(f'/etc/systemd/system/{name}.service', root)
        copy_path(f'/etc/systemd/system/{name}.service.d', root)
    stopped = False
    started_at = time.monotonic()
    def interrupted(signum, frame):
        raise InterruptedError(f'Interrupted by signal {signum}')
    for sig in (signal.SIGINT, signal.SIGTERM):
        signal.signal(sig, interrupted)
    try:
        stopped = True
        run('systemctl', 'stop', *native)
        writers = [n for n in names if n not in STORES and n != 'a1-user-sync']
        run('docker', 'stop', '-t', '45', *writers)
        dump(stage / 'database-counts.json', db_counts())
        run('docker', 'stop', '-t', '45', *STORES)
        assert all(not json.loads(output('docker', 'inspect', n))[0]['State']['Running'] for n in STORES)
        for path in ['/opt/sub2api-deploy', '/opt/sub2api-ap1-deploy', '/opt/giftdock/shared',
                     '/etc/x-ui', '/run/sub2api-ops']:
            copy_path(path, root)
        # Repeat the small app data directories that were pre-copied with static config.
        for c in containers:
            for mount in c['Mounts']:
                if mount['Type'] == 'volume':
                    copy_path(mount['Source'], root)
        (stage / 'snapshot.complete').write_text(time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime()) + '\n')
    finally:
        if stopped:
            run('docker', 'start', *STORES)
            run('docker', 'start', *[n for n in names if n not in STORES and n != 'a1-user-sync'])
            run('systemctl', 'start', *native)
            print(f'Source services resumed; snapshot maintenance {time.monotonic()-started_at:.1f}s', flush=True)
    # Integrity fingerprints cover only service data and artifacts, never print credential contents.
    with (stage / 'files.sha256').open('w') as manifest:
        for path in sorted(root.rglob('*')):
            if path.is_file() and not path.is_symlink():
                digest = hashlib.file_digest(path.open('rb'), 'sha256').hexdigest()
                manifest.write(f'{digest}  {path.relative_to(root)}\n')
    print('Snapshot complete', flush=True)


def restore(stage):
    assert output('hostname') == 'vmi3802347'
    assert (stage / 'snapshot.complete').exists()
    if (stage / 'restore.complete').exists():
        print('Restore already complete; proceeding to verification')
        return
    assert not output('docker', 'ps', '-aq'), 'Target contains containers; refusing to overwrite'
    run('sha256sum', '--quiet', '-c', str(stage / 'files.sha256'), cwd=stage / 'root')
    run('docker', 'load', '-i', str(stage / 'images.tar'))
    for image in json.loads((stage / 'images.json').read_text()):
        for tag in image.get('RepoTags') or []:
            if '@' not in tag:
                run('docker', 'tag', image['Id'], tag)
    if subprocess.call(['getent', 'group', 'giftdock'], stdout=subprocess.DEVNULL) != 0:
        run('groupadd', '--system', 'giftdock')
    if subprocess.call(['id', 'giftdock'], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) != 0:
        run('useradd', '--system', '-g', 'giftdock', '-d', '/opt/giftdock', '-s', '/usr/sbin/nologin', 'giftdock')
    for volume in json.loads((stage / 'volumes.json').read_text()):
        api('POST', '/volumes/create', {k: volume[k] for k in ('Name', 'Driver', 'Labels', 'Options')})
    os.chmod(stage / 'root', 0o755)
    run('cp', '-a', str(stage / 'root') + '/.', '/')
    # System account IDs differ on the fresh OS; container volume IDs stay unchanged.
    run('find', '/opt/giftdock', '-uid', '995', '-exec', 'chown', '-h', 'giftdock', '{}', '+')
    run('find', '/opt/giftdock', '-gid', '983', '-exec', 'chgrp', '-h', 'giftdock', '{}', '+')

    for network in json.loads((stage / 'networks.json').read_text()):
        if network['Name'] in ('host', 'bridge', 'none'):
            continue
        config = {k: network[k] for k in ('Name', 'Driver', 'Internal', 'EnableIPv6', 'IPAM', 'Options', 'Labels')}
        config['Options'].pop('com.docker.network.bridge.name', None)
        api('POST', '/networks/create', config)
    containers = json.loads((stage / 'containers.json').read_text())
    for container in containers:
        name = container['Name'].lstrip('/')
        api('POST', '/containers/create?name=' + urllib.parse.quote(name), container_payload(container))
    run('systemctl', 'daemon-reload')
    for name in NATIVE:
        run('systemctl', 'disable', name)
    # Fresh WARP identity: never reuse another machine's tunnel registration.
    run('systemctl', 'enable', '--now', 'warp-svc')
    for attempt in range(20):
        if subprocess.call(['warp-cli', '--accept-tos', 'status'], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) == 0:
            break
        time.sleep(1)
    run('warp-cli', '--accept-tos', 'registration', 'new')
    run('warp-cli', '--accept-tos', 'mode', 'proxy')
    run('warp-cli', '--accept-tos', 'proxy', 'port', '40000')
    run('warp-cli', '--accept-tos', 'connect')
    run('systemctl', 'enable', '--now', 'warp-docker-proxy')
    (stage / 'restore.complete').write_text('All service artifacts and containers restored; writers disabled.\n')


def guard(enable):
    for command, chain, parent in [('iptables', 'VMI-STAGE-OUT', 'OUTPUT'), ('ip6tables', 'VMI6-STAGE-OUT', 'OUTPUT'),
                                   ('iptables', 'VMI-STAGE-FWD', 'DOCKER-USER'), ('ip6tables', 'VMI6-STAGE-FWD', 'FORWARD')]:
        if enable:
            subprocess.run([command, '-N', chain], stderr=subprocess.DEVNULL)
            run(command, '-F', chain)
            run(command, '-A', chain, '-m', 'conntrack', '--ctstate', 'ESTABLISHED,RELATED', '-j', 'RETURN')
            run(command, '-A', chain, '-o', 'lo', '-j', 'RETURN')
            if command == 'iptables':
                run(command, '-A', chain, '-d', '172.16.0.0/12', '-j', 'RETURN')
            run(command, '-A', chain, '-j', 'REJECT')
            if subprocess.call([command, '-C', parent, '-j', chain], stderr=subprocess.DEVNULL):
                run(command, '-I', parent, '1', '-j', chain)
        else:
            subprocess.run([command, '-D', parent, '-j', chain], stderr=subprocess.DEVNULL)
            subprocess.run([command, '-F', chain], stderr=subprocess.DEVNULL)
            subprocess.run([command, '-X', chain], stderr=subprocess.DEVNULL)


def reset_data(stage):
    assert output('hostname') == 'vmi3802347'
    assert not output('docker', 'ps', '-q'), 'Target containers must be stopped for data reset'
    for name in NATIVE:
        assert subprocess.call(['systemctl', 'is-active', '--quiet', name]) != 0, name + ' still running'
    paths = {'/etc/x-ui', '/opt/giftdock/shared'}
    for container in json.loads((stage / 'containers.json').read_text()):
        for mount in container['Mounts']:
            if mount['RW']:
                paths.add(mount['Source'])
    for path in sorted(paths):
        original = stage / 'root' / path.lstrip('/')
        assert original.is_dir(), 'Missing snapshot data directory: ' + path
        run('rsync', '-a', '--delete', '--checksum', str(original) + '/', path + '/')
    run('find', '/opt/giftdock', '-uid', '995', '-exec', 'chown', '-h', 'giftdock', '{}', '+')
    run('find', '/opt/giftdock', '-gid', '983', '-exec', 'chgrp', '-h', 'giftdock', '{}', '+')
    customization = stage / 'xui-domain.py'
    if customization.exists():
        run('python3', str(customization), 'apply', str(stage))


def verify(stage):
    assert (stage / 'restore.complete').exists()
    reset_data(stage)
    containers = json.loads((stage / 'containers.json').read_text())
    app_names = ['sub2api', 'sub2api-ap1', 'sub2api-3dbooks', 'lobehub-gateway-1', 'lobehub-lobe-1', 'tyvi-caddy']
    trace = output('curl', '--noproxy', '', '--socks5-hostname', '127.0.0.1:40000', '-fsS',
                   '--retry', '8', '--retry-all-errors', '--retry-delay', '2', '--max-time', '8',
                   'https://www.cloudflare.com/cdn-cgi/trace')
    assert any(line in ('warp=on', 'warp=plus') for line in trace.splitlines()), 'WARP egress failed'
    # Stop existing proxy tunnels too, so validation cannot refresh production OAuth tokens.
    run('systemctl', 'stop', 'warp-docker-proxy', 'warp-svc')
    guard(True)
    report = {'checks': [], 'snapshot': (stage / 'snapshot.complete').read_text().strip(), 'dns_changed': False}
    try:
        run('docker', 'start', *STORES)
        for name, user, db in [('sub2api-postgres', 'sub2api', 'sub2api'), ('lobehub-postgresql-1', 'postgres', 'lobechat')]:
            for attempt in range(60):
                if subprocess.call(['docker', 'exec', name, 'pg_isready', '-U', user, '-d', db], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) == 0:
                    break
                time.sleep(1)
            else:
                raise RuntimeError(f'{name} failed readiness')
        actual = db_counts()
        assert actual == json.loads((stage / 'database-counts.json').read_text()), 'Database counts mismatch'
        report['database_counts'] = actual
        for dbfile in [Path('/etc/x-ui/x-ui.db'), *Path('/opt/giftdock/shared').rglob('*.db')]:
            with sqlite3.connect('file:' + str(dbfile) + '?mode=ro', uri=True) as connection:
                assert connection.execute('pragma integrity_check').fetchone()[0] == 'ok', f'SQLite integrity: {dbfile}'
            report['checks'].append(f'SQLite integrity: {dbfile}')
        run('docker', 'start', *app_names)
        run('systemctl', 'start', 'giftdock', 'x-ui')
        urls = [('sub2api-main', 'http://127.0.0.1:8081/health'), ('sub2api-a1', 'http://127.0.0.1:8082/health'),
                ('sub2api-3dbooks', 'http://127.0.0.1:8083/health'), ('giftdock', 'http://127.0.0.1:3010/'),
                ('lobehub', 'http://127.0.0.1:13210/signin'), ('gateway', 'http://127.0.0.1:18787/health'),
                ('rustfs', 'http://127.0.0.1:19001/health')]
        for label, url in urls:
            run('curl', '--noproxy', '*', '-kfSs', '--retry', '20', '--retry-all-errors', '--retry-delay', '2',
                '--max-time', '5', '-o', '/dev/null', url)
            report['checks'].append(label + ': HTTP OK')
        for domain in ['api.upit.top', 'ap1.upit.top', 'api.3dbooks.top', 'a2t.upit.top']:
            run('curl', '--noproxy', '*', '-kfSs', '--resolve', domain + ':443:127.0.0.1',
                '--max-time', '10', '-o', '/dev/null', 'https://' + domain + '/health')
            report['checks'].append(domain + ': HTTPS origin OK')
        for domain, path, expected in [('lobe.upit.top', '/signin', '200'), ('giftdock.date', '/', '308'),
                                       ('origin.giftdock.date', '/', '403'), ('shop.giftdock.date', '/', '200')]:
            status = output('curl', '--noproxy', '*', '-ksS', '--resolve', domain + ':443:127.0.0.1',
                            '--max-time', '15', '-o', '/dev/null', '-w', '%{http_code}', 'https://' + domain + path)
            assert status == expected, f'{domain}: expected source HTTP {expected}, received {status}'
            report['checks'].append(domain + ': HTTPS matches source HTTP ' + status)
        for name in app_names:
            current = json.loads(output('docker', 'inspect', name))[0]
            original = next(c for c in containers if c['Name'] == '/' + name)
            assert current['Image'] == original['Image'], 'Image changed: ' + name
        assert subprocess.call(['systemctl', 'is-active', '--quiet', 'x-ui']) == 0
        with sqlite3.connect('file:/etc/x-ui/x-ui.db?mode=ro', uri=True) as connection:
            web_path = connection.execute("select value from settings where key='webBasePath'").fetchone()[0]
        with sqlite3.connect('file:/etc/x-ui/x-ui.db?mode=ro', uri=True) as connection:
            web_domain = connection.execute("select value from settings where key='webDomain'").fetchone()[0]
        run('curl', '--noproxy', '*', '-fSs', '--max-time', '10', '-H', 'Host: ' + (web_domain or '127.0.0.1'),
            '-o', '/dev/null', 'http://127.0.0.1:15045/' + web_path.strip('/') + '/')
        run('/usr/local/x-ui/bin/xray-linux-amd64', 'run', '-test', '-config', '/usr/local/x-ui/bin/config.json',
            stdout=subprocess.DEVNULL)
        report['checks'].append('x-ui login HTTP OK; Xray config valid; identical deployed binary copied')
    finally:
        run('systemctl', 'stop', *NATIVE)
        active = output('docker', 'ps', '-q').split()
        if active:
            run('docker', 'stop', '-t', '45', *active)
        guard(False)
        # Startup runs retention jobs; restore the untouched snapshot after testing.
        reset_data(stage)
        run('systemctl', 'start', 'warp-svc', 'warp-docker-proxy')
    report['state'] = 'verified_standby_all_business_services_stopped'
    dump(stage / 'verification.json', report)
    print(json.dumps(report, indent=2))


def selfcheck():
    fixture = {'Id': 'a' * 64, 'Image': 'sha256:immutable', 'Config': {'Image': 'mutable:latest', 'Hostname': 'a' * 12},
               'HostConfig': {'AutoRemove': True, 'RestartPolicy': {'Name': 'always'}},
               'Mounts': [{'Type': 'volume', 'Name': 'database', 'Destination': '/data', 'RW': True}],
               'NetworkSettings': {'Networks': {'service': {'Aliases': ['db'], 'IPAddress': '172.19.0.2'}}}}
    payload = container_payload(fixture)
    assert payload['Image'] == 'sha256:immutable' and 'Hostname' not in payload
    assert payload['HostConfig']['Binds'] == ['database:/data:rw']
    assert payload['HostConfig']['RestartPolicy']['Name'] == 'no' and not payload['HostConfig']['AutoRemove']
    assert payload['NetworkingConfig']['EndpointsConfig']['service']['IPAMConfig']['IPv4Address'] == '172.19.0.2'
    assert fixture['HostConfig']['AutoRemove'], 'Payload conversion mutated source'
    print('Migration safety selfcheck passed')


def permissions(stage):
    assert output('hostname') == 'vmi3802347'
    os.chmod(stage / 'root', 0o755)
    os.chmod('/', 0o755)
    run('runuser', '-u', 'giftdock', '--', 'test', '-x', '/opt/giftdock/current/bin/dujiao-server')


if __name__ == '__main__':
    os.umask(0o077)
    if sys.argv[1] == 'selfcheck':
        selfcheck()
    else:
        globals()[sys.argv[1]](Path(sys.argv[2]))
