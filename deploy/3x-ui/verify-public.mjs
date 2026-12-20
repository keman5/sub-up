import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { createRequire } from 'node:module';

// Cloudflare blocks this VPS's outbound requests; verify public HTTPS from the Mac.
const require = createRequire('/tmp/3x-ui-update-20261130/source/frontend/package.json');
const yaml = require('js-yaml');
const host = process.env.XUI_SSH_HOST || 'tyvi';
try {
  assert.ok(['tyvi', '51tokens'].includes(host));
  const info = JSON.parse(execFileSync('ssh', [host, 'sudo -n python3 -'], {
    input: `import sqlite3,json
from urllib.parse import urlsplit
c=sqlite3.connect('file:/etc/x-ui/x-ui.db?mode=ro',uri=True)
s=dict(c.execute('select key,value from settings'))
i=c.execute("select sub_id from clients where enable=1 and sub_id!='' order by id limit 1").fetchone()[0]
servers=[r[0] for r in c.execute("select share_addr from inbounds where enable=1 and share_addr_strategy='custom'")]
u=urlsplit(s['subClashURI'])
print(json.dumps({'base':u.scheme+'://'+u.netloc+s['webBasePath'],'yaml':s['subClashURI'].rstrip('/')+'/'+i+'?view=raw','servers':servers}))
`, encoding: 'utf8',
  }));
  assert.equal(new URL(info.base).hostname, host === '51tokens' ? '51token-ui.upit.top' : '3x-ui.upit.top');
  const login = await fetch(info.base, { signal: AbortSignal.timeout(15000) });
  assert.equal(login.status, 200, 'Public login status');
  assert.match(await login.text(), /<html/i);
  const sponsors = await fetch(info.base + 'sponsors', { signal: AbortSignal.timeout(15000) });
  assert.equal(sponsors.status, 200, 'Public sponsors status');
  const sponsorData = await sponsors.json();
  assert.equal(sponsorData.success, true);
  assert.deepEqual(sponsorData.obj.sponsors, []);
  assert.ok(!sponsorData.obj.contact);
  const logo = await fetch(info.base + 'sponsors/logo/ad.png', { signal: AbortSignal.timeout(15000) });
  assert.equal(logo.status, 404, 'Sponsor logo status');
  const download = await fetch(info.yaml, { signal: AbortSignal.timeout(15000) });
  assert.equal(download.status, 200, 'YAML download status');
  assert.match(download.headers.get('content-type'), /application\/yaml/i);
  assert.match(download.headers.get('content-disposition'), /subscription\.yaml/);
  const data = yaml.load(await download.text());
  assert.ok(data.proxies?.length > 0);
  assert.ok(data.proxies.every(p => p.type && p.port && info.servers.includes(p.server)));
  console.log(JSON.stringify({ success: true, origin: 'Mac public HTTPS', hostname: new URL(info.base).hostname, login: true, ads_disabled: true, yaml_download: true, proxy_count: data.proxies.length, proxy_servers_match_live_config: true }));
} catch (error) {
  console.error('Public verification failed: ' + error.name);
  process.exitCode = 1;
}
