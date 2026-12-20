import concurrent.futures
import contextlib
import http.client
import json
import math
from pathlib import Path
import socket
import subprocess
import tempfile
import time


ASSET = 'https://test.upit.top/assets/phonetic-head.glb'
XRAY = Path('/usr/local/x-ui/bin')


def cpu_sample():
    with open('/proc/stat') as stats:
        fields = list(map(int, stats.readline().split()[1:9]))
    return sum(fields), fields[3] + fields[4], fields[7]


def api():
    conn = http.client.HTTPConnection('127.0.0.1', 8081, timeout=5)
    try:
        conn.request('GET', '/api/v1/settings/public')
        response = conn.getresponse()
        ok = response.status == 200
        response.read()
        return ok
    finally:
        conn.close()


def proxy(port, size=131072):
    result = subprocess.run([
        'curl', '-fsS', '--noproxy', '', '--proxy', f'socks5h://127.0.0.1:{port}',
        '--range', f'0-{size - 1}', '--max-filesize', str(size),
        '--max-time', '8', '-o', '/dev/null', '-w', '%{http_code} %{size_download}', ASSET,
    ], capture_output=True, text=True)
    return result.returncode == 0 and result.stdout == f'206 {size}'


def timed(task):
    start = time.monotonic()
    try:
        ok = task()
    except OSError:
        ok = False
    return ok, (time.monotonic() - start) * 1000


def summary(results):
    latencies = sorted(ms for ok, ms in results if ok)
    return {
        'success': len(latencies), 'total': len(results),
        'p95_ms': round(latencies[math.ceil(len(latencies) * 0.95) - 1]) if latencies else None,
    }


def measure(port):
    assert api() and proxy(port), 'Baseline request failed'
    for users in (8, 16, 32, 64):
        cpu_start = cpu_sample()
        start = time.monotonic()
        api_results, proxy_results = [], []
        with concurrent.futures.ThreadPoolExecutor(max_workers=2 * users) as executor:
            for wave in range(4):
                api_jobs = []
                proxy_jobs = []
                for _ in range(users):
                    api_jobs.append(executor.submit(timed, api))
                    proxy_jobs.append(executor.submit(timed, lambda: proxy(port)))
                api_results.extend(job.result() for job in api_jobs)
                proxy_results.extend(job.result() for job in proxy_jobs)
                if wave != 3:
                    time.sleep(1)
        elapsed = time.monotonic() - start
        total, idle, steal = (end - begin for end, begin in zip(cpu_sample(), cpu_start))
        busy_pct = round(100 * (total - idle) / total, 1)
        api_report, proxy_report = summary(api_results), summary(proxy_results)
        print(json.dumps({
            'users': users, 'api': api_report, 'proxy': proxy_report, 'seconds': round(elapsed, 2),
            'proxy_mbps': round(proxy_report['success'] * 131072 * 8 / elapsed / 1e6, 1),
            'cpu_busy_pct': busy_pct, 'cpu_steal_pct': round(100 * steal / total, 1),
        }), flush=True)
        if (api_report['success'] != len(api_results) or proxy_report['success'] != len(proxy_results)
                or busy_pct >= 85 or proxy_report['p95_ms'] > 2500):
            break


def main():
    config = json.loads((XRAY / 'config.json').read_text())
    inbound = next(item for item in config['inbounds'] if item['protocol'] == 'vless')
    assert inbound['streamSettings']['network'] == 'ws'
    client = inbound['settings']['clients'][0]
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        port = sock.getsockname()[1]
    client_config = {
        'log': {'loglevel': 'none'},
        'inbounds': [{'port': port, 'listen': '127.0.0.1', 'protocol': 'socks'}],
        'outbounds': [{
            'protocol': 'vless',
            'settings': {'vnext': [{'address': '127.0.0.1', 'port': inbound['port'],
                                     'users': [{'id': client['id'], 'encryption': 'none'}]}]},
            'streamSettings': {'network': 'ws', 'wsSettings': inbound['streamSettings']['wsSettings']},
        }],
    }
    with tempfile.TemporaryDirectory(prefix='vps-capacity-') as stage:
        path = Path(stage) / 'client.json'
        path.write_text(json.dumps(client_config))
        with subprocess.Popen([str(XRAY / 'xray-linux-amd64'), 'run', '-c', str(path)],
                              stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL) as process:
            try:
                for _ in range(20):
                    if process.poll() is not None:
                        raise RuntimeError('Local benchmark proxy exited')
                    with contextlib.suppress(OSError):
                        with socket.create_connection(('127.0.0.1', port), timeout=0.1):
                            break
                    time.sleep(0.1)
                measure(port)
            finally:
                if process.poll() is None:
                    process.terminate()


if __name__ == '__main__':
    main()
