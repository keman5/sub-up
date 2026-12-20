#!/usr/bin/env python3
"""Bounded bandwidth checks and real VLESS client checks; never print client credentials."""
import base64
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import socket
import statistics
import subprocess
import sys
import time
from urllib.parse import parse_qs, urlsplit

HOSTS = [('51tokens', '89.116.220.139', 22222), ('tyvi', '38.247.128.121', 7035), ('vmi', '77.216.157.56', 22)]
REMOTE_BENCH = '''import concurrent.futures,json,subprocess,time,statistics
def curl(args):
 p=subprocess.run(['curl','--noproxy','*','-fsS','--connect-timeout','8','--max-time','30',*args],capture_output=True,text=True)
 if p.returncode: return {'error':p.returncode}
 return p.stdout.strip()
lat=[]
for _ in range(5):
 r=curl(['-o','/dev/null','-w','%{time_starttransfer}','https://www.cloudflare.com/cdn-cgi/trace'])
 if isinstance(r,str): lat.append(float(r)*1000)
start=time.monotonic()
with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:
 down=list(pool.map(lambda _:curl(['-o','/dev/null','-w','%{size_download}','https://speed.cloudflare.com/__down?bytes=25000000']),range(4)))
elapsed=time.monotonic()-start
download=sum(float(x) for x in down if isinstance(x,str))*8/elapsed/1e6
p=subprocess.run(['curl','--noproxy','*','-fsS','--connect-timeout','8','--max-time','40','-X','POST','--data-binary','@-','-o','/dev/null','-w','%{speed_upload}','https://speed.cloudflare.com/__up'],input=bytes(20000000),capture_output=True)
upload=float(p.stdout)*8/1e6 if p.returncode==0 else None
warp=[]
if __import__('os').path.exists('/usr/bin/warp-cli'):
 for _ in range(5):
  p=subprocess.run(['curl','--noproxy','','--socks5-hostname','127.0.0.1:40000','-fsS','--max-time','10','-o','/dev/null','-w','%{time_starttransfer}','https://www.cloudflare.com/cdn-cgi/trace'],capture_output=True,text=True)
  if p.returncode==0:warp.append(float(p.stdout)*1000)
print(json.dumps({'internet_download_mbps':round(download,2),'internet_upload_mbps':round(upload,2) if upload else None,'cloudflare_https_median_ms':round(statistics.median(lat),1) if lat else None,'warp_https_median_ms':round(statistics.median(warp),1) if warp else None,'download_successes':sum(isinstance(x,str) for x in down)}))
'''

EXPORT = '''import base64,http.client,json,sqlite3,urllib.parse
expected='77.216.157.56'
c=sqlite3.connect('file:/etc/x-ui/x-ui.db?mode=ro',uri=True)
s=dict(c.execute('select key,value from settings'))
links={}
for (sid,) in c.execute("select sub_id from clients where enable=1 and sub_id<>''"):
 h=http.client.HTTPConnection('127.0.0.1',int(s['subPort']),timeout=10)
 h.request('GET',s['subPath']+urllib.parse.quote(sid,safe=''),headers={'Host':s.get('subDomain') or expected,'User-Agent':'v2rayNG/1.8.5'})
 r=h.getresponse();b=r.read();h.close()
 if r.status!=200:continue
 for line in base64.b64decode(b).decode().splitlines():
  u=urllib.parse.urlsplit(line)
  if u.scheme=='vless' and u.hostname==expected:links.setdefault(u.port,line)
for iid,port,raw in c.execute("select id,port,stream_settings from inbounds where enable=1 and protocol='vless'"):
 t=json.loads(raw)
 if port in links or t.get('security')!='reality':continue
 client=c.execute('select c.uuid,coalesce(ci.flow_override,c.flow) from clients c join client_inbounds ci on ci.client_id=c.id where ci.inbound_id=? and c.enable=1 limit 1',(iid,)).fetchone()
 if not client:continue
 r=t['realitySettings'];rs=r['settings']
 q={'type':t['network'],'security':'reality','sni':r['serverNames'][0],'pbk':rs['publicKey'],'sid':r['shortIds'][0],'fp':rs.get('fingerprint','chrome'),'spx':rs.get('spiderX','/'),'flow':client[1] or ''}
 links[port]='vless://'+client[0]+'@'+expected+':'+str(port)+'?'+urllib.parse.urlencode(q)
print(json.dumps(list(links.values())))
'''


def ssh(host, command, **kwargs):
    return subprocess.run(['ssh', '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=12', host, command], check=True, **kwargs)


def client_outbound(link, address=None):
    u = urlsplit(link)
    q = {k: v[0] for k, v in parse_qs(u.query).items()}
    assert u.scheme == 'vless' and (u.hostname, u.port) in [('77.216.157.56', 31982), ('77.216.157.56', 31983), ('89.116.220.139', 31982), ('89.116.220.139', 8443), ('38.247.128.121', 31984), ('38.247.128.121', 31985)]
    user = {'id': u.username, 'encryption': q.get('encryption', 'none')}
    if q.get('flow'):
        user['flow'] = q['flow']
    stream = {'network': q.get('type', 'tcp'), 'security': q.get('security', 'none')}
    if stream['security'] == 'reality':
        stream['realitySettings'] = {'serverName': q['sni'], 'fingerprint': q.get('fp', 'chrome'),
                                     'password': q['pbk'], 'shortId': q.get('sid', ''), 'spiderX': q.get('spx', '/')}
    if stream['network'] == 'ws':
        stream['wsSettings'] = {'path': q.get('path', '/')}
        if q.get('host'):
            stream['wsSettings']['headers'] = {'Host': q['host']}
    return {'protocol': 'vless', 'settings': {'vnext': [{'address': address or u.hostname, 'port': u.port, 'users': [user]}]}, 'streamSettings': stream}


def local_link(host, directory):
    control = str(directory / ('ssh-' + host))
    cmd = ['ssh', '-S', control, '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=12', '-o', 'Compression=no']
    subprocess.run(cmd + ['-MfN', host], check=True, capture_output=True)
    size = 16 * 1024 * 1024
    try:
        started = time.monotonic()
        result = subprocess.run(cmd + [host, f'head -c {size} /dev/zero'], stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=True)
        down = len(result.stdout) * 8 / (time.monotonic() - started) / 1e6
        started = time.monotonic()
        subprocess.run(cmd + [host, 'wc -c >/dev/null'], input=bytes(size), stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, check=True)
        up = size * 8 / (time.monotonic() - started) / 1e6
        return {'mac_download_mbps': round(down, 2), 'mac_upload_mbps': round(up, 2)}
    finally:
        subprocess.run(cmd + ['-O', 'exit', host], capture_output=True)


def proxy_check(binary, outbound, directory, name, interface=None):
    if outbound['streamSettings']['security'] == 'reality':
        binary = binary.with_name('xray-new')
    if interface:
        outbound['streamSettings']['sockopt'] = {'interface': interface}
    with socket.socket() as listener:
        listener.bind(('127.0.0.1', 0))
        port = listener.getsockname()[1]
    config = {'log': {'loglevel': 'debug'}, 'inbounds': [{'listen': '127.0.0.1', 'port': port, 'protocol': 'socks',
               'settings': {'auth': 'noauth', 'udp': False}}], 'outbounds': [outbound]}
    path = directory / (name + '.json')
    path.write_text(json.dumps(config))
    os.chmod(path, 0o600)
    validation = subprocess.run([str(binary), 'run', '-test', '-config', str(path)], capture_output=True, text=True)
    if validation.returncode:
        message = validation.stdout + validation.stderr
        for node in outbound['settings']['vnext']:
            for user in node['users']:
                message = message.replace(user['id'], '[redacted]')
        for value in outbound['streamSettings'].get('realitySettings', {}).values():
            if isinstance(value, str) and len(value) > 5:
                message = message.replace(value, '[redacted]')
        raise RuntimeError('Xray configuration check failed: ' + message[-1500:])
    log_path = directory / (name + '.log')
    with log_path.open('w') as log, subprocess.Popen([str(binary), 'run', '-config', str(path)], stdout=log, stderr=log) as process:
        try:
            for _ in range(50):
                try:
                    with socket.create_connection(('127.0.0.1', port), timeout=0.1):
                        break
                except OSError:
                    if process.poll() is not None:
                        raise RuntimeError('Local Xray client failed startup')
                    time.sleep(0.1)
            times = []
            failures = 0
            command = ['curl', '--noproxy', '', '--socks5-hostname', f'127.0.0.1:{port}', '-fsS', '--max-time', '15', '-o', '/dev/null']
            for _ in range(5):
                p = subprocess.run(command + ['-w', '%{time_starttransfer}', 'https://www.gstatic.com/generate_204'], capture_output=True, text=True)
                if p.returncode == 0:
                    times.append(float(p.stdout) * 1000)
                else:
                    failures += 1
            p = subprocess.run(command + ['--max-time', '45', '-w', '%{speed_download} %{size_download} %{http_code}', 'https://speed.cloudflare.com/__down?bytes=5000000'], capture_output=True, text=True)
            download = p.stdout.split()
            measured_download = len(download) == 3 and download[2] == '200' and float(download[1]) > 0
            if not times:
                log.flush()
                lines = [line for line in log_path.read_text().splitlines() if any(word in line.lower() for word in ['failed', 'error', 'invalid'])]
                message = '\n'.join(lines[-4:])
                for node in outbound['settings']['vnext']:
                    for user in node['users']:
                        message = message.replace(user['id'], '[redacted]')
                for value in outbound['streamSettings'].get('realitySettings', {}).values():
                    if isinstance(value, str) and len(value) > 5:
                        message = message.replace(value, '[redacted]')
                print(name + ' diagnostics: ' + message, file=sys.stderr)
            return {'route': name, 'interface': interface or 'system-route', 'https_median_ms': round(statistics.median(times), 1) if times else None,
                    'https_min_ms': round(min(times), 1) if times else None, 'successes': len(times), 'failures': failures,
                    'download_mbps': round(float(download[0]) * 8 / 1e6, 2) if measured_download else None,
                    'download_bytes': int(float(download[1])) if measured_download else 0,
                    'download_complete': p.returncode == 0, 'download_error': p.stderr.strip() if p.returncode else None}
        finally:
            process.terminate()
            process.wait(timeout=10)
            path.unlink(missing_ok=True)


def main(directory, proxies_only=False):
    result = {'time_utc': time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime()), 'servers': [], 'proxies': []}
    if proxies_only and Path('server-results.json').exists():
        result = json.loads(Path('server-results.json').read_text())
        result['proxies'] = []
    interface = None
    if sys.platform == 'darwin':
        default_route = subprocess.check_output(['route', '-n', 'get', 'default'], text=True)
        interface = next(line.split(':', 1)[1].strip() for line in default_route.splitlines() if 'interface:' in line)
        result['proxy_test_interface'] = interface
        for row, (_, address, port) in zip(result['servers'], HOSTS):
            samples = []
            for _ in range(5):
                with socket.socket() as connection:
                    connection.setsockopt(socket.IPPROTO_IP, 25, socket.if_nametoindex(interface))
                    connection.settimeout(8)
                    started = time.monotonic()
                    connection.connect((address, port))
                    samples.append((time.monotonic() - started) * 1000)
            row['mac_direct_tcp_median_ms'] = round(statistics.median(samples), 1)
    for host, address, port in ([] if proxies_only else HOSTS):
        print('Benchmarking ' + host, file=sys.stderr, flush=True)
        latencies = []
        for _ in range(5):
            started = time.monotonic()
            with socket.socket() as connection:
                if interface:
                    connection.setsockopt(socket.IPPROTO_IP, 25, socket.if_nametoindex(interface))
                connection.settimeout(8)
                connection.connect((address, port))
                latencies.append((time.monotonic() - started) * 1000)
        r = ssh(host, 'python3 -', input=REMOTE_BENCH, text=True, capture_output=True)
        row = json.loads(r.stdout)
        row.update({'host': host, 'ip': address, 'mac_tcp_connect_median_ms': round(statistics.median(latencies), 1)})
        if interface:
            row['mac_direct_tcp_median_ms'] = row['mac_tcp_connect_median_ms']
        row.update(local_link(host, directory))
        result['servers'].append(row)
        Path('server-results.json').write_text(json.dumps(result, indent=2) + '\n')
    for host, address in [('vmi', '77.216.157.56'), ('51tokens', '89.116.220.139')]:
        raw = ssh(host, 'python3 -', input=EXPORT.replace("expected='77.216.157.56'", 'expected=' + repr(address)), text=True, capture_output=True)
        links = json.loads(raw.stdout)
        assert links, 'No active published proxy links found on ' + host
        for link in links:
            port = urlsplit(link).port
            print('Testing proxy ' + host + ':' + str(port), file=sys.stderr, flush=True)
            outbound = client_outbound(link)
            result['proxies'].append(proxy_check(directory / 'xray', outbound, directory, host + '-' + str(port), interface))
            if host == 'vmi' and port == 31983:
                result['proxies'].append(proxy_check(directory / 'xray', client_outbound(link, '38.247.128.121'), directory, 'tyvi-forward-to-vmi-reality', interface))
            Path('proxy-results.json').write_text(json.dumps(result, indent=2) + '\n')
    print(json.dumps(result, indent=2))


def selfcheck():
    compile(EXPORT, '<private-export>', 'exec')
    compile(REMOTE_BENCH, '<remote-benchmark>', 'exec')
    sample = 'vless://00000000-0000-0000-0000-000000000001@77.216.157.56:31983?type=tcp&security=reality&sni=example.com&pbk=test&sid=00&flow=xtls-rprx-vision'
    c = client_outbound(sample)
    assert c['settings']['vnext'][0]['port'] == 31983
    assert c['streamSettings']['realitySettings']['serverName'] == 'example.com'
    assert client_outbound(sample, '38.247.128.121')['settings']['vnext'][0]['address'] == '38.247.128.121'
    # Keep validation failures from exposing real subscription URLs.
    try:
        client_outbound(sample.replace('77.216.157.56', 'other.invalid'))
    except AssertionError:
        pass
    else:
        raise AssertionError('Unrecognized proxy endpoint accepted')


if __name__ == '__main__':
    os.umask(0o077)
    if sys.argv[1] == 'selfcheck':
        selfcheck()
    else:
        main(Path(sys.argv[2]), sys.argv[1] == 'proxies')
