#!/usr/bin/env python3
"""Verify public HTTPS from two VPSs after browser-only DNS edits."""
import concurrent.futures
import datetime
import json
from pathlib import Path
import subprocess

receipt = json.loads(Path('dns-changes.json').read_text())
origin = json.loads(Path('origin-readiness.json').read_text())
services = [(r['hostname'],r['path'],301 if r['hostname']=='giftdock.date' else r['expected']) for r in origin['services']
            if r['hostname'] not in [*receipt['unpublished_legacy_aliases'],'3x-ui.upit.top']]
services.append(('3x-ui.upit.top','/',302))
assert len(services)==11
REMOTE = '''import concurrent.futures,http.client,json,time
services=SERVICES_LITERAL
redirects={'giftdock.date':'https://shop.giftdock.date/','giftdock.rayshop.bid':'https://shop.giftdock.date/'}
def check(item):
 domain,path,expected=item
 status=0;error=None
 for attempt in range(3):
  connection=http.client.HTTPSConnection(domain,timeout=12)
  try:
   connection.request('GET',path,headers={'User-Agent':'curl/8.7.1','Cache-Control':'no-cache'})
   response=connection.getresponse();response.read();status=response.status
   location=response.getheader('Location') if domain in redirects or domain=='3x-ui.upit.top' else None
   old_panel_ok=domain!='3x-ui.upit.top' or (location and location.startswith('/') and not location.startswith('//'))
   if status==expected and old_panel_ok and (domain not in redirects or location==redirects[domain]):
    if domain=='3x-ui.upit.top':location='[private panel path on old VPS]'
    return {'hostname':domain,'status':status,'expected':expected,'passed':True,'public_tls_valid':True,'attempts':attempt+1,'public_redirect':location}
  except Exception as e:error=type(e).__name__
  finally:connection.close()
  if attempt<2:time.sleep(1)
 return {'hostname':domain,'status':status,'expected':expected,'passed':False,'error':error}
with concurrent.futures.ThreadPoolExecutor(max_workers=4) as pool:print(json.dumps(list(pool.map(check,services))))
'''.replace('SERVICES_LITERAL',repr(services))


def check_host(host):
    result=subprocess.run(['ssh','-o','BatchMode=yes','-o','ConnectTimeout=12',host,'python3 -'],input=REMOTE,text=True,capture_output=True,check=True,timeout=150)
    return host,json.loads(result.stdout)


with concurrent.futures.ThreadPoolExecutor(max_workers=2) as pool:
    results=dict(pool.map(check_host,['vmi','51tokens']))
report={'time_utc':datetime.datetime.now(datetime.timezone.utc).isoformat(),'target_ip':receipt['new_ip'],
        'dns_changed_via_browser':True,'changed_records':len(receipt['changed'])-len(receipt.get('retained_on_old_vps',[])),
        'retained_on_old_vps':receipt.get('retained_on_old_vps',[]),'public_https_checks':results}
Path('public-verification.json').write_text(json.dumps(report,indent=2)+'\n')
print(json.dumps(report,indent=2))
assert all(row['passed'] for rows in results.values() for row in rows),'Public HTTPS validation failed'
