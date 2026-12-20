#!/usr/bin/env python3
"""Prepare origin routes and check every migrated public hostname; no DNS writes."""
import json
import os
from pathlib import Path
import subprocess
import sys

SERVICES = [
    ('lobe.upit.top', '/signin', 200),
    ('api.upit.top', '/health', 200),
    ('api.51tokens.upit.top', '/health', 200),
    ('ap1.upit.top', '/health', 200),
    ('ap1.51tokens.upit.top', '/health', 200),
    ('api.3dbooks.top', '/health', 200),
    ('a2t.upit.top', '/health', 200),
    ('tmi.upit.top', '/', 302),
    ('shop.giftdock.date', '/', 200),
    ('origin.giftdock.date', '/', 403),
    ('giftdock.date', '/', 308),
    ('giftdock.rayshop.bid', '/', 308),
]


def run(stage):
    assert subprocess.check_output(['hostname'], text=True).strip() == 'vmi3802347'
    rows=[]
    for domain,path,expected in SERVICES:
        result=subprocess.run(['curl','--noproxy','*','--resolve',domain+':443:127.0.0.1','-ksS','--connect-timeout','4','--max-time','15','-o','/dev/null','-w','%{http_code}','https://'+domain+path],capture_output=True,text=True)
        status=int(result.stdout) if result.stdout.isdigit() else 0
        rows.append({'hostname':domain,'path':path,'http_status':status,'expected':expected,'passed':result.returncode==0 and status==expected})
    report={'target_ip':'77.216.157.56','dns_changed':False,'old_panel_excluded':'3x-ui.upit.top','services':rows}
    (stage/'origin-readiness.json').write_text(json.dumps(report,indent=2)+'\n')
    print(json.dumps(report,indent=2))
    assert all(r['passed'] for r in rows),'Origin readiness failed'


if __name__=='__main__':
    os.umask(0o077)
    run(Path(sys.argv[1]))
