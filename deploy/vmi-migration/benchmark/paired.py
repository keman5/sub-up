#!/usr/bin/env python3
"""Compare physical-interface SSH transfers with each VPS's own REALITY proxy."""
import concurrent.futures
import contextlib
import datetime
import json
import os
from pathlib import Path
import subprocess
import sys
import time

import benchmark as b
import sustained as s

DOWNLOAD = 2 * 1024 * 1024
UPLOAD = 512 * 1024


def transfer_ssh(command, host, upload=False):
    size = UPLOAD if upload else DOWNLOAD
    started = time.monotonic()
    try:
        p = subprocess.run(command + [host, 'wc -c' if upload else f'head -c {size} /dev/zero'],
                           input=bytes(size) if upload else None, capture_output=True, timeout=12)
        elapsed = time.monotonic()-started
        count = size if upload and p.returncode == 0 and p.stdout.strip() == str(size).encode() else (len(p.stdout) if not upload else 0)
        return {'value': count*8/elapsed/1e6 if count else None, 'bytes': count,
                'complete': p.returncode == 0 and count == size, 'duration_s': round(elapsed, 3)}
    except subprocess.TimeoutExpired as error:
        count = len(error.stdout or b'') if not upload else 0
        return {'value': count*8/(time.monotonic()-started)/1e6 if count else None,
                'bytes': count, 'complete': False, 'error': 'timeout'}


def transfer_proxy(port, upload=False):
    args = ['curl', '--noproxy', '', '--socks5-hostname', f'127.0.0.1:{port}', '-fsS',
            '--connect-timeout', '5', '--max-time', '12', '-o', '/dev/null',
            '-w', '%{http_code} %{size_download} %{size_upload} %{speed_download} %{speed_upload} %{time_total}']
    if upload:
        args += ['-X', 'POST', '-H', 'Expect:', '--data-binary', '@-', 'https://speed.cloudflare.com/__up']
    else:
        args += ['--range', f'0-{DOWNLOAD-1}', 'https://proof.ovh.net/files/10Mb.dat']
    p = subprocess.run(args, input=bytes(UPLOAD) if upload else None, capture_output=True)
    values = p.stdout.decode().split()
    if len(values) != 6:
        return {'value': None, 'complete': False, 'curl_exit': p.returncode}
    count = int(float(values[2 if upload else 1]))
    status = int(values[0])
    measured = status in [200, 206] and count > 0
    return {'value': float(values[4 if upload else 3])*8/1e6 if measured else None,
            'bytes': count, 'complete': p.returncode == 0 and measured and count == (UPLOAD if upload else DOWNLOAD),
            'curl_exit': p.returncode, 'http_status': status, 'duration_s': float(values[5])}


def run(directory):
    route = subprocess.check_output(['route', '-n', 'get', 'default'], text=True)
    interface = next(x.split(':', 1)[1].strip() for x in route.splitlines() if 'interface:' in x)
    stamp = time.strftime('%Y%m%d-%H%M%S')
    output = Path('paired-' + stamp)
    output.mkdir(mode=0o700)
    records = []
    stage = '/opt/tyvi-paired-benchmark-' + stamp
    print('Output: ' + str(output.resolve()), flush=True)
    with contextlib.ExitStack() as stack:
        # Reuse the isolated native-node helper; production forwards stay running.
        helper = Path('old_tyvi_remote.py').read_text().replace('tyvi-benchmark-xray', 'tyvi-paired-xray').replace('tyvi-benchmark-cleanup', 'tyvi-paired-cleanup').replace('--on-active=12m', '--on-active=20m').replace('RuntimeMaxSec=720', 'RuntimeMaxSec=1200')
        b.ssh('tyvi', 'sudo install -d -m 700 ' + stage)
        b.ssh('tyvi', 'sudo tee ' + stage + '/remote.py >/dev/null', input=helper, text=True)
        def cleanup_old():
            b.ssh('tyvi', 'sudo python3 ' + stage + '/remote.py cleanup ' + stage, stdout=subprocess.DEVNULL)
        stack.callback(cleanup_old)
        raw = b.ssh('tyvi', 'sudo python3 ' + stage + '/remote.py setup ' + stage, capture_output=True, text=True)
        links = {'tyvi': next(x for x in json.loads(raw.stdout) if b.urlsplit(x).port == 31985)}
        for host, address, _ in b.HOSTS:
            if host == 'tyvi':
                continue
            raw = b.ssh(host, 'python3 -', input=b.EXPORT.replace("expected='77.216.157.56'", 'expected=' + repr(address)), text=True, capture_output=True)
            links[host] = next(x for x in json.loads(raw.stdout) if 'security=reality' in x)
        proxies = {host: s.start_proxy(directory, link, host+'-real', interface, stack) for host, link in links.items()}
        commands = {}
        peers = []
        for host, _, _ in b.HOSTS:
            command = ['ssh', '-S', str(directory / ('direct-'+host)), '-o', 'BatchMode=yes',
                       '-o', 'ConnectTimeout=12', '-o', 'Compression=no', '-o', 'ServerAliveInterval=10',
                       '-o', 'ServerAliveCountMax=2', '-o', f'ProxyCommand=nc -b {interface} %h %p']
            stack.callback(subprocess.run, command + ['-O', 'exit', host], capture_output=True, timeout=10)
            subprocess.run(command + ['-M', '-fN', host], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=20)
            peer = subprocess.check_output(command + [host, 'printf "%s" "$SSH_CONNECTION"'], text=True, timeout=10).split()[0]
            peers.append(peer)
            commands[host] = command
            assert s.proxy_latency(proxies[host])['complete'], 'Proxy preflight failed: '+host
        assert len(set(peers)) == 1, 'Direct SSH paths do not share the physical WAN source'
        print('Direct SSH verified on '+interface+'; all three native REALITY nodes ready', flush=True)
        def record(host, path, kind, i, elapsed, result):
            row = {'host': host, 'path': path, 'kind': kind, 'round': i+1, 'elapsed_s': round(elapsed, 3),
                   'time_utc': datetime.datetime.now(datetime.timezone.utc).isoformat(), **result}
            records.append(row)
            with (output / 'samples.jsonl').open('a') as file:
                file.write(json.dumps(row)+'\n')
        paths = [(host, path) for host, _, _ in b.HOSTS for path in ['direct', 'proxy']]
        started = time.monotonic()
        with concurrent.futures.ThreadPoolExecutor(max_workers=6) as pool:
            for i in range(31):
                time.sleep(max(0, started+i*10-time.monotonic()))
                elapsed = time.monotonic()-started
                jobs = []
                for host, address, port in b.HOSTS:
                    jobs += [(host, 'direct', pool.submit(s.tcp, address, port, interface)),
                             (host, 'proxy', pool.submit(s.proxy_latency, proxies[host]))]
                for host, path, job in jobs:
                    record(host, path, 'latency_ms', i, elapsed, job.result())
                order = paths[i % len(paths):] + paths[:i % len(paths)]
                for host, path in order:
                    result = transfer_ssh(commands[host], host) if path == 'direct' else transfer_proxy(proxies[host])
                    record(host, path, 'download_mbps', i, time.monotonic()-started, result)
                if i < 5:
                    for host, path in order:
                        result = transfer_ssh(commands[host], host, True) if path == 'direct' else transfer_proxy(proxies[host], True)
                        record(host, path, 'upload_mbps', i, time.monotonic()-started, result)
                if i % 3 == 0:
                    print(f"Round {i+1}/31; elapsed {time.monotonic()-started:.1f}s", flush=True)
        duration = time.monotonic()-started
    report = {'duration_s': round(duration, 2), 'interface': interface, 'download_bytes': DOWNLOAD,
              'upload_bytes': UPLOAD, 'bandwidth_tests_serial': True, 'native_tyvi': True,
              'direct_method': 'SSH via nc bound to physical interface', 'proxy_method': 'native REALITY SOCKS',
              'proxy_download_source': 'https://proof.ovh.net/files/10Mb.dat', 'proxy_upload_source': 'https://speed.cloudflare.com/__up',
              'old_test_stage': stage, 'servers': {}}
    for host, _, _ in b.HOSTS:
        report['servers'][host] = {}
        for path in ['direct', 'proxy']:
            item = {}
            for kind, expected in [('latency_ms', 31), ('download_mbps', 31), ('upload_mbps', 5)]:
                rows = [r for r in records if r['host'] == host and r['path'] == path and r['kind'] == kind]
                assert len(rows) == expected
                if kind == 'latency_ms':
                    assert rows[-1]['elapsed_s'] >= 300
                item[kind] = {**s.stats([r['value'] for r in rows]), 'attempts': len(rows),
                              'incomplete': sum(not r['complete'] for r in rows),
                              'complete_only': s.stats([r['value'] for r in rows if r['complete']])}
            report['servers'][host][path] = item
    (output / 'summary.json').write_text(json.dumps(report, indent=2)+'\n')
    print(json.dumps(report, indent=2), flush=True)


if __name__ == '__main__':
    os.umask(0o077)
    if sys.argv[1] == 'selfcheck':
        assert DOWNLOAD == 2097152 and UPLOAD == 524288
        assert len([(h, p) for h, _, _ in b.HOSTS for p in ['direct', 'proxy']]) == 6
        assert s.stats([None, 1, 2, 3])['median'] == 2
    else:
        run(Path(sys.argv[1]))
