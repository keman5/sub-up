import json
import os
from pathlib import Path
import select
import shlex
import socket
import statistics
import subprocess
import tempfile
import time


HOSTS = (('51tokens', '89.116.220.139', 22222), ('tyvi', '38.247.128.121', 7035))
WINDOW = 10
CHUNK = bytes(65536)


def transfer(ssh, upload):
    send = 'import os\nwhile True: os.write(1, bytes(65536))'
    receive = (
        'import os,time\nstart=time.monotonic(); count=0\n'
        'while chunk := os.read(0,65536): count+=len(chunk)\n'
        'print(count, time.monotonic()-start)'
    )
    remote = 'python3 -c ' + shlex.quote(receive if upload else send)
    with subprocess.Popen(ssh + [remote], stdin=subprocess.PIPE, stdout=subprocess.PIPE) as child:
        clock = time.monotonic()
        count = 0
        pipe = child.stdin if upload else child.stdout
        os.set_blocking(pipe.fileno(), False)
        while (remaining := WINDOW - (time.monotonic() - clock)) > 0:
            readable, writable, _ = select.select([] if upload else [pipe], [pipe] if upload else [], [], remaining)
            if writable:
                os.write(pipe.fileno(), CHUNK)
            elif readable:
                chunk = os.read(pipe.fileno(), len(CHUNK))
                if not chunk:
                    break
                count += len(chunk)
        if upload:
            pipe.close()
            child.wait(timeout=30)
            if child.returncode:
                raise RuntimeError('Uplink SSH process failed')
            count, elapsed = map(float, child.stdout.read().split())
        else:
            elapsed = time.monotonic() - clock
            child.terminate()
        if count <= 0:
            raise RuntimeError('No data transferred')
        return round(count * 8 / elapsed / 1e6, 2)


def main():
    with tempfile.TemporaryDirectory(prefix='vlink-', dir='/tmp') as directory:
        for host, address, port in HOSTS:
            latencies = []
            for _ in range(9):
                start = time.monotonic()
                with socket.create_connection((address, port), timeout=4):
                    latencies.append((time.monotonic() - start) * 1000)
            path = str(Path(directory) / host)
            base = ['ssh', '-S', path, '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=8',
                    '-o', 'Compression=no']
            subprocess.run(base + ['-MfN', host], check=True)
            try:
                cmd = base + ['-T', host]
                download = transfer(cmd, upload=False)
                upload = transfer(cmd, upload=True)
                print(json.dumps({'host': host, 'connect_median_ms': round(statistics.median(latencies)),
                                  'connect_max_ms': round(max(latencies)), 'download_mbps': download,
                                  'upload_mbps': upload}), flush=True)
            finally:
                subprocess.run(base + ['-O', 'exit', host], stderr=subprocess.DEVNULL, check=False)


if __name__ == '__main__':
    main()
