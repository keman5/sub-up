#!/usr/bin/env python3
import concurrent.futures
import contextlib
import datetime
import json
import os
from pathlib import Path
import subprocess
import sys
import time

import sustained as s
import benchmark as b


def download(port):
    p = subprocess.run(['curl', '--noproxy', '', '--socks5-hostname', f'127.0.0.1:{port}', '-fsS',
                        '--connect-timeout', '4', '--max-time', '8', '--range', '0-5242879', '-o', '/dev/null',
                        '-w', '%{http_code} %{size_download} %{speed_download}', 'https://proof.ovh.net/files/10Mb.dat'], capture_output=True, text=True)
    values = p.stdout.split()
    measured = len(values) == 3 and values[0] in ['200', '206'] and float(values[1]) > 0
    return {'value': float(values[2])*8/1000000 if measured else None,
            'bytes': int(float(values[1])) if measured else 0, 'curl_exit': p.returncode,
            'complete': p.returncode == 0 and measured}


def run(directory):
    stamp = time.strftime('%Y%m%d-%H%M%S')
    stage = '/opt/tyvi-proxy-benchmark-' + stamp
    route = subprocess.check_output(['route', '-n', 'get', 'default'], text=True)
    interface = next(x.split(':', 1)[1].strip() for x in route.splitlines() if 'interface:' in x)
    output = Path('old-tyvi-' + stamp)
    output.mkdir(mode=0o700)
    records = []
    try:
        b.ssh('tyvi', 'sudo install -d -m 700 ' + stage)
        b.ssh('tyvi', 'sudo tee ' + stage + '/remote.py >/dev/null', input=Path('old_tyvi_remote.py').read_text(), text=True)
        raw = b.ssh('tyvi', 'sudo python3 ' + stage + '/remote.py setup ' + stage, capture_output=True, text=True)
        links = json.loads(raw.stdout)
        with contextlib.ExitStack() as stack, concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
            proxies = {}
            for link in links:
                name = 'tyvi-native-' + ('reality' if b.urlsplit(link).port == 31985 else 'ws')
                proxies[name] = s.start_proxy(directory, link, name, interface, stack)
            assert len(proxies) == 2
            for name, port in proxies.items():
                for _ in range(3):
                    if s.proxy_latency(port)['complete']:
                        break
                else:
                    raise RuntimeError('Proxy preflight failed: ' + name)
            started = time.monotonic()
            print('Output: ' + str(output.resolve()), flush=True)
            for i in range(31):
                time.sleep(max(0, started + i*10-time.monotonic()))
                elapsed = time.monotonic()-started
                for kind, function in [('https', s.proxy_latency), ('download', download)]:
                    jobs = [(name, pool.submit(function, port)) for name, port in proxies.items()]
                    for name, job in jobs:
                        row = {'route': name, 'kind': kind, 'round': i+1, 'elapsed_s': round(elapsed, 3),
                               'time_utc': datetime.datetime.now(datetime.timezone.utc).isoformat(), **job.result()}
                        records.append(row)
                        with (output / 'samples.jsonl').open('a') as file:
                            file.write(json.dumps(row) + '\n')
                if i % 6 == 0:
                    print(f"Old tyvi native proxies: {i+1}/31, {elapsed:.1f}s", flush=True)
            duration = time.monotonic()-started
    finally:
        b.ssh('tyvi', 'sudo python3 ' + stage + '/remote.py cleanup ' + stage, stdout=subprocess.DEVNULL)
    report = {'duration_s': round(duration, 2), 'interface': interface, 'server': 'tyvi native Xray; no vmi forwarding',
              'temporary_ports': [31984, 31985], 'cleanup_requested': True, 'routes': {}}
    for name in proxies:
        report['routes'][name] = {}
        for kind in ['https', 'download']:
            rows = [r for r in records if r['route'] == name and r['kind'] == kind]
            assert len(rows) == 31 and rows[-1]['elapsed_s'] >= 300
            report['routes'][name][kind] = {**s.stats([r['value'] for r in rows]), 'attempts': len(rows),
                                            'incomplete': sum(not r['complete'] for r in rows)}
    (output / 'summary.json').write_text(json.dumps(report, indent=2) + '\n')
    print(json.dumps(report, indent=2), flush=True)


if __name__ == '__main__':
    os.umask(0o077)
    run(Path(sys.argv[1]))
