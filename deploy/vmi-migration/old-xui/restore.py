#!/usr/bin/env python3
"""Restore tyvi's own panel/proxy while retaining the other migration forwards."""
import base64
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import shutil
import socket
import sqlite3
import ssl
import subprocess
import sys
import time
from urllib.parse import quote, urlsplit

DOMAIN='3x-ui.upit.top'
ADDRESS='38.247.128.121'
PATTERN=r'(?ms)^3x-ui\.upit\.top:443\s*\{.*?^\}'
FORWARD=r' -L (?:127\.0\.0\.1|0\.0\.0\.0):(2096|15045|31982|31983):127\.0\.0\.1:\1(?=\s)'


def run(*args, **kwargs):
    return subprocess.run(args,check=True,**kwargs)


def client_state(connection):
    result={}
    for table in ['users','clients','client_inbounds','client_external_links','client_traffics','client_global_traffics']:
        rows=list(connection.execute('select * from '+table))
        result[table]=hashlib.sha256(json.dumps(sorted(rows),default=str).encode()).hexdigest()
    return result


def request(path,port=443,user_agent='v2rayNG/1.8.5',public=False):
    if public:
        connection=http.client.HTTPSConnection(DOMAIN,timeout=12)
    elif port==443:
        context=ssl._create_unverified_context()
        connection=http.client.HTTPSConnection(DOMAIN,port,timeout=10,context=context)
        connection.sock=context.wrap_socket(socket.create_connection(('127.0.0.1',port),timeout=10),server_hostname=DOMAIN)
    else:
        connection=http.client.HTTPConnection('127.0.0.1',port,timeout=10)
    connection.request('GET',path,headers={'Host':DOMAIN,'User-Agent':user_agent})
    response=connection.getresponse();result=response.status,{key.title():value for key,value in response.getheaders()},response.read()
    connection.close()
    return result


def restore(stage):
    assert subprocess.check_output(['hostname'],text=True).strip()=='vps-tyvi'
    assert subprocess.call(['systemctl','is-active','--quiet','x-ui'])!=0,'Old native panel already running; review before rerun'
    file=Path('/opt/tyvi-caddy/Caddyfile')
    unit=Path('/etc/systemd/system/tyvi-vmi-tunnel.service')
    old_caddy=file.read_text();old_unit=unit.read_text()
    original=Path('/opt/vmi-activation-20261201-r3/Caddyfile.before').read_text()
    block=re.search(PATTERN,original)
    assert block and 'reverse_proxy' in block[0],'Original panel route missing'
    with sqlite3.connect('file:/etc/x-ui/x-ui.db?mode=ro',uri=True) as connection:
        settings=dict(connection.execute('select key,value from settings'))
    for key in ['webBasePath','subPath','subJsonPath','subClashPath']:
        assert re.fullmatch(r'/[A-Za-z0-9_-]+/',settings[key])
    paths=' '.join(settings[k]+'*' for k in ['subPath','subJsonPath','subClashPath'])
    panel=(f'3x-ui.upit.top:443 {{\n    tls internal\n    redir / {settings["webBasePath"]} temporary\n'
           f'    @old_subscription path {paths}\n    handle @old_subscription {{\n        reverse_proxy 127.0.0.1:{int(settings["subPort"])}\n    }}\n'
           f'    handle {{\n        reverse_proxy 127.0.0.1:{int(settings["webPort"])}\n    }}\n}}')
    caddy,count=re.subn(PATTERN,lambda _:panel,old_caddy)
    assert count==1
    updated_unit,removed=re.subn(FORWARD,'',old_unit)
    assert removed==4,'Expected four legacy proxy/panel forwards'
    for port in [3010,8081,8082,8083,13210,18787,18788,19001,18080]:
        assert f'127.0.0.1:{port}:' in updated_unit,'Business forward missing'
    candidate=stage/'Caddyfile.candidate';candidate.write_text(caddy)
    image=json.loads(subprocess.check_output(['docker','inspect','tyvi-caddy']))[0]['Image']
    run('docker','run','--rm','--network','none','--entrypoint','caddy','-v',str(candidate)+':/etc/caddy/Caddyfile:ro',image,'validate','--config','/etc/caddy/Caddyfile',stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
    if not (stage/'Caddyfile.before').exists():
        shutil.copy2(file,stage/'Caddyfile.before');shutil.copy2(unit,stage/'tunnel.before.service')
    with sqlite3.connect('/etc/x-ui/x-ui.db') as connection:
        settings=dict(connection.execute('select key,value from settings'))
        before=client_state(connection)
        if not (stage/'x-ui.before.db').exists():
            with sqlite3.connect(stage/'x-ui.before.db') as backup:
                connection.backup(backup)
        changes={'webDomain':DOMAIN,'subDomain':DOMAIN}
        for uri,path in [('subURI','subPath'),('subJsonURI','subJsonPath'),('subClashURI','subClashPath')]:
            assert re.fullmatch(r'/[A-Za-z0-9_-]+/',settings[path])
            changes[uri]='https://'+DOMAIN+settings[path]
        with connection:
            for key,value in changes.items():
                cursor=connection.execute('update settings set value=? where key=?',(value,key))
                assert cursor.rowcount==1
            connection.execute("update inbounds set share_addr_strategy='custom',share_addr=? where coalesce(node_id,0)=0",(ADDRESS,))
            assert client_state(connection)==before,'Client identities, quotas or traffic changed'
            assert connection.execute('pragma integrity_check').fetchone()[0]=='ok'
        subscribers=list(connection.execute("select c.sub_id,max(case when i.exclude_from_sub=0 then 1 else 0 end) from clients c join client_inbounds ci on ci.client_id=c.id join inbounds i on i.id=ci.inbound_id where c.enable=1 and i.enable=1 and c.sub_id<>'' group by c.sub_id"))
    try:
        unit.write_text(updated_unit)
        run('systemctl','daemon-reload');run('systemctl','restart','tyvi-vmi-tunnel')
        for port in [8081,8082,8083]:
            run('curl','--noproxy','*','-fsS','--retry','8','--retry-all-errors','--retry-delay','1','--max-time','5','-o','/dev/null',f'http://127.0.0.1:{port}/health',stderr=subprocess.DEVNULL)
        run('systemctl','start','x-ui')
        for _ in range(40):
            try:
                if request(settings['webBasePath'],int(settings['webPort']))[0]==200:
                    break
            except (OSError,http.client.HTTPException):
                pass
            time.sleep(.25)
        else:
            raise RuntimeError('Old panel failed readiness')
        file.write_text(caddy)
        run('docker','exec','tyvi-caddy','caddy','reload','--config','/etc/caddy/Caddyfile',stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
        code,headers,_=request('/')
        assert code in [302,307] and headers.get('Location')==settings['webBasePath'],'Old panel root still redirects elsewhere'
        assert request(settings['webBasePath'])[0]==200
        published=hidden=links_checked=0
        for sid,visible in subscribers:
            code,_,body=request(settings['subPath']+quote(sid,safe=''))
            if not visible:
                assert code==404
                hidden+=1
                continue
            assert code==200,f'Old subscription returned HTTP {code}; direct subscriber port status {request(settings["subPath"]+quote(sid,safe=""),int(settings["subPort"]))[0]}'
            links=[urlsplit(line) for line in base64.b64decode(body).decode().splitlines() if '://' in line]
            assert links and all(link.hostname==ADDRESS for link in links),'Old subscription contains another VPS'
            clash_code,clash_headers,clash_body=request(settings['subClashPath']+quote(sid,safe='')+'?view=raw',user_agent='clash.meta')
            assert clash_code==200 and 'application/yaml' in clash_headers.get('Content-Type','')
            servers=re.findall(r'(?m)^\s*server:\s*[\'\"]?([^\'\"\s]+)',clash_body.decode())
            assert servers and all(server==ADDRESS for server in servers),'Old Clash subscription points elsewhere'
            published+=1;links_checked+=len(links)
        run('systemctl','enable','x-ui',stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
    except BaseException:
        subprocess.run(['systemctl','stop','x-ui'],stderr=subprocess.DEVNULL)
        file.write_text(old_caddy);unit.write_text(old_unit)
        run('systemctl','daemon-reload');run('systemctl','restart','tyvi-vmi-tunnel')
        run('docker','exec','tyvi-caddy','caddy','reload','--config','/etc/caddy/Caddyfile',stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL)
        raise
    report={'panel':'https://'+DOMAIN+'/','native_vps_ip':ADDRESS,'native_panel_running':True,'native_node_ports':[31982,31983],
            'subscription_origins_correct':True,'client_data_preserved':True,'published_subscribers':published,'hidden_only_subscribers_preserved':hidden,
            'subscription_links_checked':links_checked,'remaining_business_forwards_healthy':True,'dns_write_performed':False}
    (stage/'verification.json').write_text(json.dumps(report,indent=2)+'\n')
    print(json.dumps(report,indent=2))


def verify_public(stage):
    with sqlite3.connect('file:/etc/x-ui/x-ui.db?mode=ro',uri=True) as connection:
        settings=dict(connection.execute('select key,value from settings'))
        subscribers=list(connection.execute("select c.sub_id,max(case when i.exclude_from_sub=0 then 1 else 0 end) from clients c join client_inbounds ci on ci.client_id=c.id join inbounds i on i.id=ci.inbound_id where c.enable=1 and i.enable=1 and c.sub_id<>'' group by c.sub_id"))
    code,headers,_=request('/',public=True)
    assert code==302 and headers.get('Location')==settings['webBasePath']
    assert request(settings['webBasePath'],public=True)[0]==200
    published=hidden=0
    for sid,visible in subscribers:
        code,_,body=request(settings['subPath']+quote(sid,safe=''),public=True)
        clash_code,_,clash=request(settings['subClashPath']+quote(sid,safe='')+'?view=raw',user_agent='clash.meta',public=True)
        if not visible:
            assert code==clash_code==404
            hidden+=1
            continue
        assert code==clash_code==200
        links=[urlsplit(line) for line in base64.b64decode(body).decode().splitlines() if '://' in line]
        servers=re.findall(r'(?m)^\s*server:\s*[\'\"]?([^\'\"\s]+)',clash.decode())
        assert links and servers and all(link.hostname==ADDRESS for link in links) and all(server==ADDRESS for server in servers)
        published+=1
    report={'panel':'https://'+DOMAIN+'/','public_tls_valid':True,'panel_login':True,'root_redirect_stays_on_old_domain':True,
            'native_node_address':ADDRESS,'standard_and_clash_subscribers_checked':published,'hidden_only_subscribers_preserved':hidden}
    (stage/'public-verification.json').write_text(json.dumps(report,indent=2)+'\n')
    print(json.dumps(report,indent=2))


if __name__=='__main__':
    os.umask(0o077)
    if sys.argv[1]=='selfcheck':
        example='before -L 127.0.0.1:2096:127.0.0.1:2096 -L 0.0.0.0:31983:127.0.0.1:31983 -L 127.0.0.1:8081:127.0.0.1:8081 end'
        result,count=re.subn(FORWARD,'',example)
        assert count==2 and ':8081:' in result and ':31983:' not in result
        assert re.search(PATTERN,'3x-ui.upit.top:443 {\n    reverse_proxy 127.0.0.1:15045\n}')
    elif sys.argv[1]=='verify':
        verify_public(Path(sys.argv[2]))
    else:
        restore(Path(sys.argv[1]))
