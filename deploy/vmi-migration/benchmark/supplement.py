#!/usr/bin/env python3
"""Independent download source after Cloudflare's per-IP rate limit."""
import concurrent.futures
import json
import os
from pathlib import Path
import subprocess
import sys
import threading

import benchmark as b
from sustained import stats

REMOTE = '''import json,subprocess,time
start=time.monotonic();good=0
for i in range(45):
 time.sleep(max(0,start+i*2-time.monotonic()))
 p=subprocess.run(['curl','--noproxy','*','-fsS','--connect-timeout','4','--max-time','8','-o','/dev/null','-w','%{http_code} %{size_download} %{speed_download}','https://proof.ovh.net/files/10Mb.dat'],capture_output=True,text=True)
 parts=p.stdout.split()
 complete=p.returncode==0 and len(parts)==3 and parts[0]=='200' and int(float(parts[1]))==10485760
 if complete:good+=1
 print(json.dumps({'attempt':i+1,'elapsed_s':round(time.monotonic()-start,3),'complete':complete,'curl_exit':p.returncode,'http_status':int(parts[0]) if parts else None,'mbps':float(parts[2])*8/1000000 if complete else None}),flush=True)
 if good>=30:break
'''


def run(output):
    assert (output / 'summary.json').exists()
    assert not (output / 'ovh-samples.jsonl').exists()
    lock = threading.Lock()
    def host_run(host):
        rows = []
        with subprocess.Popen(['ssh', '-o', 'BatchMode=yes', '-o', 'ConnectTimeout=12', host, 'python3 -u -'],
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as process:
            process.stdin.write(REMOTE)
            process.stdin.close()
            for line in process.stdout:
                row = {'host': host, **json.loads(line)}
                rows.append(row)
                with lock:
                    with (output / 'ovh-samples.jsonl').open('a') as file:
                        file.write(json.dumps(row) + '\n')
                if row['attempt'] % 10 == 0:
                    print(host + ': ' + str(sum(r['complete'] for r in rows)) + '/30 valid downloads', flush=True)
            assert process.wait(timeout=15) == 0, 'Supplement failed: ' + host
        values = [r['mbps'] for r in rows if r['complete']]
        assert len(values) >= 30, 'Fewer than 30 valid downloads: ' + host
        return host, {**stats(values), 'attempts': len(rows), 'incomplete': sum(not r['complete'] for r in rows),
                      'duration_s': rows[-1]['elapsed_s']}
    with concurrent.futures.ThreadPoolExecutor(max_workers=3) as pool:
        result = dict(pool.map(host_run, [h for h, _, _ in b.HOSTS]))
    summary = {'source': 'https://proof.ovh.net/files/10Mb.dat', 'bytes_per_sample': 10485760, 'servers': result}
    (output / 'ovh-summary.json').write_text(json.dumps(summary, indent=2) + '\n')
    print(json.dumps(summary, indent=2))


if __name__ == '__main__':
    os.umask(0o077)
    compile(REMOTE, '<remote-supplement>', 'exec')
    run(Path(sys.argv[1]))
