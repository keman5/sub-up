#!/usr/bin/env python3
"""31 timed rounds over at least five minutes, without changing system routing."""
import concurrent.futures
import contextlib
import datetime
import json
import math
import os
from pathlib import Path
import socket
import statistics
import subprocess
import sys
import threading
import time

import benchmark as b

ROUNDS = 31
INTERVAL = 10
REMOTE = '''import concurrent.futures,json,subprocess,time
def measure(kind):
 size=25000000 if kind=='download' else 2000000
 args=['curl','--noproxy','*','-fsS','--connect-timeout','4','--max-time','8','-o','/dev/null','-w','%{http_code} %{size_download} %{size_upload} %{speed_download} %{speed_upload} %{time_starttransfer} %{time_total}']
 if kind=='download':args+=['https://speed.cloudflare.com/__down?bytes='+str(size)];payload=None
 elif kind=='upload':args+=['-X','POST','--data-binary','@-','https://speed.cloudflare.com/__up'];payload=bytes(size)
 else:args+=['https://www.cloudflare.com/cdn-cgi/trace'];payload=None
 p=subprocess.run(args,input=payload,capture_output=True)
 values=p.stdout.decode().split()
 r={'kind':kind,'curl_exit':p.returncode,'complete':p.returncode==0}
 if len(values)==7:
  r['http_status']=int(values[0]);r['duration_s']=float(values[6])
  if kind=='https':r['value']=float(values[5])*1000 if p.returncode==0 and values[0]=='200' else None
  else:
   n=1 if kind=='download' else 2
   r['bytes']=int(float(values[n]));r['complete']=r['complete'] and r['bytes']==size and values[0]=='200'
   r['value']=float(values[n+2])*8/1000000 if values[0]=='200' and r['bytes']>0 else None
 return r
start=time.monotonic()
with concurrent.futures.ThreadPoolExecutor(max_workers=3) as pool:
 for i in range(31):
  time.sleep(max(0,start+i*10-time.monotonic()))
  elapsed=time.monotonic()-start
  rows=list(pool.map(measure,['download','upload','https']))
  print(json.dumps({'round':i+1,'elapsed_s':round(elapsed,3),'measurements':rows}),flush=True)
'''


def stats(values):
    values = sorted(v for v in values if v is not None)
    if not values:
        return {'count': 0}
    return {'count': len(values), 'min': round(values[0], 2), 'median': round(statistics.median(values), 2),
            'mean': round(statistics.mean(values), 2), 'p95': round(values[math.ceil(len(values) * .95) - 1], 2),
            'max': round(values[-1], 2)}


def tcp(address, port, interface):
    started = time.monotonic()
    try:
        with socket.socket() as connection:
            connection.setsockopt(socket.IPPROTO_IP, 25, socket.if_nametoindex(interface))
            connection.settimeout(8)
            connection.connect((address, port))
        return {'value': (time.monotonic() - started) * 1000, 'complete': True}
    except OSError as error:
        return {'value': None, 'complete': False, 'error': type(error).__name__}


def proxy_latency(port):
    p = subprocess.run(['curl', '--noproxy', '', '--socks5-hostname', f'127.0.0.1:{port}',
                        '-fsS', '--connect-timeout', '4', '--max-time', '8', '-o', '/dev/null',
                        '-w', '%{http_code} %{time_starttransfer}', 'https://www.gstatic.com/generate_204'],
                       capture_output=True, text=True)
    parts = p.stdout.split()
    valid = p.returncode == 0 and len(parts) == 2 and parts[0] == '204'
    return {'value': float(parts[1]) * 1000 if valid else None, 'complete': valid, 'curl_exit': p.returncode}


def start_proxy(directory, link, name, interface, stack, address=None):
    outbound = b.client_outbound(link, address)
    outbound['streamSettings']['sockopt'] = {'interface': interface}
    binary = directory / ('xray-new' if outbound['streamSettings']['security'] == 'reality' else 'xray')
    with socket.socket() as listener:
        listener.bind(('127.0.0.1', 0))
        port = listener.getsockname()[1]
    config = {'log': {'loglevel': 'none'}, 'inbounds': [{'listen': '127.0.0.1', 'port': port,
              'protocol': 'socks', 'settings': {'auth': 'noauth', 'udp': False}}], 'outbounds': [outbound]}
    path = directory / (name + '.json')
    path.write_text(json.dumps(config))
    test = subprocess.run([str(binary), 'run', '-test', '-config', str(path)], capture_output=True)
    assert test.returncode == 0, 'Proxy configuration check failed: ' + name
    process = subprocess.Popen([str(binary), 'run', '-config', str(path)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    def stop():
        process.terminate()
        process.wait(timeout=10)
        path.unlink(missing_ok=True)
    stack.callback(stop)
    for _ in range(50):
        try:
            with socket.create_connection(('127.0.0.1', port), timeout=.1):
                return port
        except OSError:
            assert process.poll() is None, 'Proxy startup failed: ' + name
            time.sleep(.1)
    raise RuntimeError('Proxy readiness timeout: ' + name)


def run(directory):
    route = subprocess.check_output(['route', '-n', 'get', 'default'], text=True)
    interface = next(x.split(':', 1)[1].strip() for x in route.splitlines() if 'interface:' in x)
    output = Path('sustained-' + time.strftime('%Y%m%d-%H%M%S'))
    output.mkdir(mode=0o700)
    lock = threading.Lock()
    records = []
    def record(row):
        row['time_utc'] = datetime.datetime.now(datetime.timezone.utc).isoformat()
        with lock:
            records.append(row)
            with (output / 'samples.jsonl').open('a') as file:
                file.write(json.dumps(row) + '\n')
    def remote(host):
        process = subprocess.Popen(['ssh', '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=12',
                                    '-o', 'ServerAliveInterval=15', '-o', 'ServerAliveCountMax=3',
                                    host, 'python3 -u -'], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                                   stderr=subprocess.PIPE, text=True)
        try:
            process.stdin.write(REMOTE)
            process.stdin.close()
            for line in process.stdout:
                row = json.loads(line)
                record({'category': 'server', 'host': host, **row})
                if row['round'] in [1, 7, 13, 19, 25, 31]:
                    print(f"{host}: {row['round']}/{ROUNDS}, {row['elapsed_s']:.1f}s", flush=True)
            assert process.wait(timeout=20) == 0, 'Remote measurement failed: ' + host
        finally:
            if process.poll() is None:
                process.terminate()
                process.wait(timeout=10)
    print('Output: ' + str(output.resolve()), flush=True)
    with contextlib.ExitStack() as stack:
        proxies = {}
        for host, address in [('vmi', '77.216.157.56'), ('51tokens', '89.116.220.139')]:
            raw = b.ssh(host, 'python3 -', input=b.EXPORT.replace("expected='77.216.157.56'", 'expected=' + repr(address)), text=True, capture_output=True)
            for link in json.loads(raw.stdout):
                port = b.urlsplit(link).port
                name = host + '-' + str(port)
                proxies[name] = start_proxy(directory, link, name, interface, stack)
                if host == 'vmi' and port == 31983:
                    name = 'tyvi-forward-to-vmi-reality'
                    proxies[name] = start_proxy(directory, link, name, interface, stack, '38.247.128.121')
        assert len(proxies) == 5
        started = time.monotonic()
        with concurrent.futures.ThreadPoolExecutor(max_workers=3) as servers, concurrent.futures.ThreadPoolExecutor(max_workers=8) as clients:
            remote_jobs = [servers.submit(remote, host) for host, _, _ in b.HOSTS]
            for i in range(ROUNDS):
                time.sleep(max(0, started + i * INTERVAL - time.monotonic()))
                elapsed = time.monotonic() - started
                jobs = [(host, 'tcp', clients.submit(tcp, address, port, interface)) for host, address, port in b.HOSTS]
                jobs += [(name, 'proxy', clients.submit(proxy_latency, port)) for name, port in proxies.items()]
                for name, kind, job in jobs:
                    record({'category': kind, 'host': name, 'round': i+1, 'elapsed_s': round(elapsed, 3), **job.result()})
            for job in remote_jobs:
                job.result()
        duration = time.monotonic() - started
    summary = {'duration_s': round(duration, 2), 'rounds': ROUNDS, 'interval_s': INTERVAL,
               'interface': interface, 'server_download_bytes_per_round': 25000000,
               'server_upload_bytes_per_round': 2000000, 'servers': {}, 'proxies': {}}
    for host, _, _ in b.HOSTS:
        rows = [r for r in records if r['category'] == 'server' and r['host'] == host]
        assert len(rows) == ROUNDS and rows[-1]['elapsed_s'] >= 300, 'Incomplete server run: ' + host
        item = {'rounds': len(rows), 'first_to_last_sample_s': round(rows[-1]['elapsed_s']-rows[0]['elapsed_s'], 2)}
        for kind in ['download', 'upload', 'https']:
            samples = [m for r in rows for m in r['measurements'] if m['kind'] == kind]
            item[kind] = {**stats([m.get('value') for m in samples]),
                          'complete': sum(m['complete'] for m in samples),
                          'incomplete': sum(not m['complete'] for m in samples)}
        samples = [r for r in records if r['category'] == 'tcp' and r['host'] == host]
        assert len(samples) == ROUNDS
        item['direct_tcp_ms'] = {**stats([r['value'] for r in samples]), 'failures': sum(not r['complete'] for r in samples)}
        summary['servers'][host] = item
    for name in proxies:
        samples = [r for r in records if r['category'] == 'proxy' and r['host'] == name]
        assert len(samples) == ROUNDS and samples[-1]['elapsed_s'] >= 300
        summary['proxies'][name] = {**stats([r['value'] for r in samples]), 'failures': sum(not r['complete'] for r in samples)}
    (output / 'summary.json').write_text(json.dumps(summary, indent=2) + '\n')
    print(json.dumps(summary, indent=2), flush=True)


if __name__ == '__main__':
    os.umask(0o077)
    if sys.argv[1] == 'selfcheck':
        compile(REMOTE, '<remote-sustained>', 'exec')
        assert stats([None, 3, 1, 2])['median'] == 2
        assert stats(range(1, 32))['p95'] == 30
        assert stats([]) == {'count': 0}
        assert (ROUNDS-1)*INTERVAL >= 300
    else:
        run(Path(sys.argv[1]))
