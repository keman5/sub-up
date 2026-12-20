#!/usr/bin/python3
import concurrent.futures
import fcntl
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
from urllib.parse import urlencode
from urllib.request import Request, urlopen


EDGE = Path('/opt/cf-origin-ssl')
IMPORT = 'import luke-domains.caddy'
CADDY = ['docker', 'exec', 'cf-origin-ssl', 'caddy']
PUBLIC_IP = '89.116.220.139'
LABEL = r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?'
DOMAIN = re.compile(rf'(?:{LABEL}\.)+[a-z](?:[a-z0-9-]{{0,61}}[a-z0-9])?')
GOOGLE_DNS = 'https://dns.google/resolve'
CLOUDFLARE_DNS = 'https://cloudflare-dns.com/dns-query'


def dns(name, kind, resolver=GOOGLE_DNS):
    query = urlencode({'name': name + '.', 'type': kind})
    request = Request(resolver + '?' + query, headers={'Accept': 'application/dns-json'})
    with urlopen(request, timeout=4) as response:
        data = json.loads(response.read(65536))
    if data['Status'] not in (0, 3):
        raise RuntimeError(f'DNS lookup failed for {name}')
    return {item['data'] for item in data.get('Answer', [])
            if item['type'] == kind and item['name'].lower().rstrip('.') == name}


def approved(domain, proof, lookup=dns):
    if lookup(domain, 1) != {PUBLIC_IP}:
        return False
    return bool({proof, f'"{proof}"'} & lookup('_luke-verify.' + domain, 16))


def confirmed(domain, proof):
    # A cached negative from one resolver should not undo a verified route.
    return approved(domain, proof) or approved(
        domain, proof, lambda name, kind: dns(name, kind, CLOUDFLARE_DNS))


def routes(domains):
    return ''.join(f'{domain} {{\n    reverse_proxy 127.0.0.1:4319\n}}\n\n'
                   f'http://{domain} {{\n    redir https://{domain}{{uri}} permanent\n}}\n\n'
                   for domain in sorted(domains))


def apply(domains):
    generated = EDGE / 'luke-domains.caddy'
    new = '# Managed by luke-domains.\n\n' + routes(domains)
    old = generated.read_text()
    if old == new:
        return
    main = (EDGE / 'Caddyfile').read_text()
    if main.splitlines().count(IMPORT) != 1:
        raise RuntimeError('Expected one luke-domains import in the main Caddyfile')
    with tempfile.TemporaryDirectory(prefix='.luke-domains.', dir=EDGE) as tmp:
        stage = Path(tmp)
        # Keep the candidate in the same directory as the main file for relative imports.
        candidate = Path(str(stage) + '.caddy')
        try:
            candidate.write_text(main.replace('\n' + IMPORT + '\n', '\n' + new + '\n', 1))
            subprocess.run(CADDY + ['validate', '--config', '/etc/caddy/' + candidate.name,
                                  '--adapter', 'caddyfile'], check=True, timeout=15)
        finally:
            candidate.unlink(missing_ok=True)
        replacement, rollback = stage / 'new', stage / 'old'
        replacement.write_text(new)
        rollback.write_text(old)
        if (EDGE / 'Caddyfile').read_text() != main:
            raise RuntimeError('The main Caddyfile changed during validation')
        os.replace(replacement, generated)
        try:
            subprocess.run(CADDY + ['reload', '--config', '/etc/caddy/Caddyfile',
                                  '--adapter', 'caddyfile'], check=True, timeout=20)
        except BaseException:
            os.replace(rollback, generated)
            raise


def main():
    proof = Path('/usr/share/luke-domains/dns-proof').read_text().strip()
    with open('/run/lock/luke-domains.lock', 'w') as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        raw = subprocess.check_output([
            'runuser', '-u', 'luke', '--', '/usr/local/bin/luke-shell', '-c',
            'test -f /home/luke/kol-web/domains.txt && head -c 8193 /home/luke/kol-web/domains.txt',
        ], timeout=5)
        if len(raw) > 8192:
            raise ValueError('domains.txt exceeds 8 KiB')
        domains = {line.strip().lower() for line in raw.decode('ascii').splitlines()
                   if line.strip() and not line.lstrip().startswith('#')}
        if len(domains) > 16 or any(len(d) > 253 or not DOMAIN.fullmatch(d) for d in domains):
            raise ValueError('domains.txt accepts up to 16 exact public domain names')
        with concurrent.futures.ThreadPoolExecutor(max_workers=4) as workers:
            checks = workers.map(lambda domain: confirmed(domain, proof), sorted(domains))
            enabled = [domain for domain, allow in zip(sorted(domains), checks) if allow]
        apply(enabled)
        status = '\n'.join(f'{domain} {"configured" if domain in enabled else "waiting for DNS"}'
                           for domain in sorted(domains))
        Path('/usr/share/luke-domains/status').write_text(status + '\n' if status else '')


if __name__ == '__main__':
    main()
