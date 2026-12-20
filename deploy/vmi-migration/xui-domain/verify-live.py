#!/usr/bin/env python3
"""Read-only verification of active panel and subscription configuration."""
import base64
import http.client
import importlib.util
import json
from pathlib import Path
import re
import sqlite3
import subprocess
import sys
from urllib.parse import quote, urlsplit

spec = importlib.util.spec_from_file_location('domain', Path(__file__).with_name('configure.py'))
d = importlib.util.module_from_spec(spec)
spec.loader.exec_module(d)
public = len(sys.argv) > 1 and sys.argv[1] == 'public'


def request(path, user_agent='migration-check'):
    if not public:
        return d.request(path, user_agent)
    connection = http.client.HTTPSConnection(d.DOMAIN, timeout=20)
    connection.request('GET', path, headers={'User-Agent': user_agent})
    response = connection.getresponse()
    result = response.status, {key.title(): value for key, value in response.getheaders()}, response.read()
    connection.close()
    return result


with sqlite3.connect('file:/etc/x-ui/x-ui.db?mode=ro', uri=True) as connection:
    settings = dict(connection.execute('select key,value from settings'))
    subscribers = list(connection.execute("select c.sub_id,max(case when i.exclude_from_sub=0 then 1 else 0 end) from clients c join client_inbounds ci on ci.client_id=c.id join inbounds i on i.id=ci.inbound_id where c.enable=1 and i.enable=1 and c.sub_id<>'' group by c.sub_id"))
assert all(settings[k] == v for k, v in d.settings_changes(settings).items())
assert request('/')[0] in (302, 307)
assert request(settings['webBasePath'])[0] == 200
published = hidden = links_checked = 0
for sid, visible in subscribers:
    suffix = quote(sid, safe='')
    code, _, body = request(settings['subPath'] + suffix, 'v2rayNG/1.8.5')
    clash_code, headers, clash = request(settings['subClashPath'] + suffix + '?view=raw', 'clash.meta')
    if not visible:
        assert code == clash_code == 404
        hidden += 1
        continue
    assert code == clash_code == 200
    links = [urlsplit(line) for line in base64.b64decode(body).decode().splitlines() if '://' in line]
    assert links and all(link.hostname == d.ADDRESS for link in links)
    servers = re.findall(r'(?m)^\s*server:\s*[\'\"]?([^\'\"\s]+)', clash.decode())
    assert servers and all(server == d.ADDRESS for server in servers)
    assert 'application/yaml' in headers.get('Content-Type', '')
    links_checked += len(links)
    published += 1
subprocess.run(['/usr/local/x-ui/bin/xray-linux-amd64', 'run', '-test', '-config', '/usr/local/x-ui/bin/config.json'], check=True, stdout=subprocess.DEVNULL)
print(json.dumps({'state': 'verified_active', 'panel_origin': d.ORIGIN, 'node_address': d.ADDRESS,
                  'panel_login': True, 'subscription_origins_https': True, 'published_subscribers': published,
                  'hidden_only_subscribers': hidden, 'node_links_checked': links_checked,
                  'json_subscription_enabled': settings['subJsonEnable'] == 'true', 'dns_changed': False,
                  'public_https_verified': public}, indent=2))
