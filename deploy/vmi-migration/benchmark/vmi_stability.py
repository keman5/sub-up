#!/usr/bin/env python3
"""Five-minute vmi stability retest, reusing the paired test methods."""
import concurrent.futures
import contextlib
import datetime
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time

import benchmark as b
import paired as p
import sustained as s

ADDRESS = '77.216.157.56'


def ping_summary(text):
    match = re.search(r'(\d+) packets transmitted, (\d+) packets received', text)
    assert match, 'ICMP summary missing'
    sent, received = map(int, match.groups())
    values = [float(v) for v in re.findall(r' time=([\d.]+) ms', text)]
    return {'sent': sent, 'received': received, 'loss_percent': round((sent-received)*100/sent, 2),
            'rtt_ms': s.stats(values)}


def run(directory):
    route = subprocess.check_output(['route', '-n', 'get', 'default'], text=True)
    interface = next(x.split(':', 1)[1].strip() for x in route.splitlines() if 'interface:' in x)
    output = Path('vmi-stability-' + time.strftime('%Y%m%d-%H%M%S'))
    output.mkdir(mode=0o700)
    print('Output: ' + str(output.resolve()), flush=True)
    records = []
    def record(path, kind, i, elapsed, result):
        row = {'path': path, 'kind': kind, 'round': i+1, 'elapsed_s': round(elapsed, 3),
               'time_utc': datetime.datetime.now(datetime.timezone.utc).isoformat(), **result}
        records.append(row)
        with (output / 'samples.jsonl').open('a') as file:
            file.write(json.dumps(row)+'\n')
    with contextlib.ExitStack() as stack:
        raw = b.ssh('vmi', 'python3 -', input=b.EXPORT, text=True, capture_output=True)
        link = next(x for x in json.loads(raw.stdout) if 'security=reality' in x)
        port = s.start_proxy(directory, link, 'vmi-real', interface, stack)
        command = ['ssh', '-S', str(directory/'direct-vmi'), '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=12',
                   '-o', 'Compression=no', '-o', 'ServerAliveInterval=10', '-o', 'ServerAliveCountMax=2',
                   '-o', f'ProxyCommand=nc -b {interface} %h %p']
        stack.callback(subprocess.run, command+['-O', 'exit', 'vmi'], capture_output=True, timeout=10)
        subprocess.run(command+['-M', '-fN', 'vmi'], check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=20)
        assert s.proxy_latency(port)['complete'], 'REALITY preflight failed'
        ping_file = stack.enter_context((output/'ping.txt').open('w'))
        ping = subprocess.Popen(['/sbin/ping', '-n', '-b', interface, '-c', '301', '-i', '1', '-W', '1000', ADDRESS],
                                stdout=ping_file, stderr=subprocess.STDOUT, env={**os.environ, 'LC_ALL': 'C'})
        def stop_ping():
            if ping.poll() is None:
                ping.terminate()
                ping.wait(timeout=5)
        stack.callback(stop_ping)
        started = time.monotonic()
        with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
            for i in range(31):
                time.sleep(max(0, started+i*10-time.monotonic()))
                elapsed = time.monotonic()-started
                jobs = [('direct', pool.submit(s.tcp, ADDRESS, 22, interface)), ('proxy', pool.submit(s.proxy_latency, port))]
                for path, job in jobs:
                    record(path, 'latency_ms', i, elapsed, job.result())
                order = ['direct', 'proxy'] if i%2 == 0 else ['proxy', 'direct']
                for path in order:
                    result = p.transfer_ssh(command, 'vmi') if path == 'direct' else p.transfer_proxy(port)
                    record(path, 'download_mbps', i, time.monotonic()-started, result)
                if i < 5:
                    for path in order:
                        result = p.transfer_ssh(command, 'vmi', True) if path == 'direct' else p.transfer_proxy(port, True)
                        record(path, 'upload_mbps', i, time.monotonic()-started, result)
                if i%6 == 0:
                    print(f"Round {i+1}/31; elapsed {time.monotonic()-started:.1f}s; incomplete {sum(not r['complete'] for r in records)}", flush=True)
        ping.wait(timeout=15)
        ping_file.flush()
        duration = time.monotonic()-started
    report = {'duration_s': round(duration, 2), 'interface': interface, 'icmp': ping_summary((output/'ping.txt').read_text()),
              'paths': {}, 'download_bytes': p.DOWNLOAD, 'upload_bytes': p.UPLOAD}
    assert duration >= 300 and report['icmp']['sent'] == 301
    for path in ['direct', 'proxy']:
        report['paths'][path] = {}
        for kind, expected in [('latency_ms', 31), ('download_mbps', 31), ('upload_mbps', 5)]:
            rows = [r for r in records if r['path']==path and r['kind']==kind]
            assert len(rows)==expected
            if kind=='latency_ms':
                assert rows[-1]['elapsed_s']>=300
            report['paths'][path][kind] = {**s.stats([r['value'] for r in rows]), 'attempts': len(rows),
                                          'incomplete': sum(not r['complete'] for r in rows),
                                          'complete_only': s.stats([r['value'] for r in rows if r['complete']])}
        report['paths'][path]['https_above_1500ms'] = sum(r['value'] is not None and r['value']>1500 for r in records if r['path']==path and r['kind']=='latency_ms') if path=='proxy' else None
    (output/'summary.json').write_text(json.dumps(report, indent=2)+'\n')
    print(json.dumps(report, indent=2), flush=True)


if __name__ == '__main__':
    os.umask(0o077)
    if sys.argv[1]=='selfcheck':
        result = ping_summary('x time=200.0 ms\nx time=300.0 ms\n3 packets transmitted, 2 packets received')
        assert result['loss_percent']==33.33 and result['rtt_ms']['median']==250
    else:
        run(Path(sys.argv[1]))
