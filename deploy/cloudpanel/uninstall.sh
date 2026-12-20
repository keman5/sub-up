#!/usr/bin/env bash
set -euo pipefail
mode=${1:---check}
case "$mode" in --check|--apply) ;; *) echo 'Usage: uninstall.sh [--check|--apply]' >&2; exit 2;; esac
ssh tyvi sudo -n bash -s -- "$mode" <<'REMOTE'
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
test "$(hostname)" = vps-tyvi
test ! -e /root/.nvm
db=/home/clp/htdocs/app/data/db.sq3
test "$(sqlite3 -readonly "$db" 'SELECT (SELECT count(*) FROM site)+(SELECT count(*) FROM "database")+(SELECT count(*) FROM cron_job)+(SELECT count(*) FROM ssh_user)+(SELECT count(*) FROM ftp_user);')" = 0
test -z "$(mysql --defaults-extra-file=/etc/mysql/debian.cnf -N -e "SHOW DATABASES;" | grep -Ev '^(information_schema|mysql|performance_schema|sys)$' || true)"
test -z "$(redis-cli -p 6379 --raw info keyspace | grep '^db' || true)"
postqueue -p | grep -q 'Mail queue is empty'
for service in giftdock giftdock-backend x-ui a1-user-sync docker; do systemctl is-active --quiet "$service"; done
for port in 8081 8082 8083; do curl -fsS --max-time 15 "http://127.0.0.1:$port/health"; done
for url in http://127.0.0.1:3010/ http://127.0.0.1:13210/signin; do
  test "$(curl -sS --max-time 20 -o /dev/null -w '%{http_code}' "$url")" = 200
done
before_containers=$(docker ps --format '{{.Names}} {{.ID}}' | sort)
before_bytes=$(df -B1 --output=used / | tail -1 | tr -d ' ')
mapfile -t packages < <(dpkg-query -W -f='${binary:Package}\t${db:Status-Abbrev}\n' | awk '$2 == "ii" && ($1 ~ /^(cloudpanel$|php[0-9.]|php-common$|libnginx-|nginx|mysql-|mysql$|varnish$|libvarnishapi|proftpd|memcached$|uwsgi|redis-server$|postfix$|bsd-mailx$)/) {print $1}')
test "${#packages[@]}" -gt 0
plan=$(apt-get -s purge "${packages[@]}")
! printf '%s\n' "$plan" | grep -q '^Inst '
planned=$(printf '%s\n' "$plan" | awk '/^(Remv|Purg) / {sub(/:amd64$/, "", $2); print $2}' | sort -u)
requested=$(printf '%s\n' "${packages[@]}" | sed 's/:amd64$//' | sort -u)
test "$planned" = "$requested"
printf '\nPurge plan: %s packages\n' "${#packages[@]}"
printf '%s\n' "$plan" | grep -E 'disk space|to remove|will be REMOVED' || true
if [ "$1" != --apply ]; then echo 'Checks passed; no changes made.'; exit 0; fi

# The vendor hook assumes a login shell, but this host has locked the panel account.
python3 - <<'PY'
from pathlib import Path
p = Path('/var/lib/dpkg/info/cloudpanel.prerm')
text = p.read_text()
old = 'su -c "/usr/bin/clpctl cloudpanel:delete:sites" clp'
assert text.count(old) == 1
p.write_text(text.replace(old, 'su -s /bin/bash -c "/usr/bin/clpctl cloudpanel:delete:sites" clp'))
PY
systemctl disable --now clp-agent clp-nginx clp-php-fpm
apt-mark manual fail2ban ufw
apt-get -y purge "${packages[@]}"

python3 - <<'PY'
from pathlib import Path
import shutil
import subprocess

block = '\npanel.upit.top {\n    tls internal\n    redir https://panel.upit.top:8443{uri} 302\n}\n'
def without_panel(text):
    assert text.count(block) == 1, 'Panel route changed; refusing to modify Caddy'
    return text.replace(block, '', 1)
assert without_panel('before\n' + block + 'after\n') == 'before\nafter\n'
p = Path('/opt/tyvi-caddy/Caddyfile')
original = p.read_text()
p.write_text(without_panel(original))
try:
    subprocess.run(['docker', 'exec', 'tyvi-caddy', 'caddy', 'validate', '--config', '/etc/caddy/Caddyfile'], check=True)
    subprocess.run(['docker', 'exec', 'tyvi-caddy', 'caddy', 'reload', '--config', '/etc/caddy/Caddyfile'], check=True)
except BaseException:
    p.write_text(original)
    raise

paths = [
    '/home/clp', '/home/mysql', '/tmp/cloudpanel', '/etc/nginx', '/etc/php',
    '/etc/mysql', '/var/lib/mysql', '/var/lib/mysql-files', '/var/lib/mysql-keyring',
    '/var/log/mysql', '/var/log/nginx', '/var/log/cloudpanel', '/var/log/clp-agent',
    '/var/lib/redis', '/var/log/redis',
    '/var/www/html/index.nginx-debian.html',
    '/etc/proftpd', '/var/log/proftpd', '/etc/varnish', '/var/lib/varnish',
    '/etc/uwsgi', '/var/log/uwsgi', '/usr/sbin/clp-agent', '/usr/bin/clpctl',
    '/usr/lib/systemd/system/clp-agent.service',
    '/usr/lib/systemd/system/clp-nginx.service', '/usr/lib/systemd/system/clp-php-fpm.service',
    '/etc/apt/sources.list.d/packages.cloudpanel.io.list',
    '/etc/apt/preferences.d/00packages.cloudpanel.io.pref',
    '/etc/apt/trusted.gpg.d/cloudpanel-keyring.gpg', '/etc/sudoers.d/cloudpanel',
    '/etc/cron.d/clp', '/etc/update-motd.d/10-cloudpanel',
]
paths += [str(p) for p in Path('/opt/tyvi-caddy').glob('Caddyfile.panel-stage.*')]
paths += [str(p) for p in Path('/var/log').glob('php*-fpm.log*')]
paths += [str(p) for p in Path('/var/cache/apt/archives').glob('*+clp*')]
paths += [str(p) for p in Path('/var/lib/apt/lists').glob('*cloudpanel*')]
for name in paths:
    p = Path(name)
    if p.is_symlink() or p.is_file():
        p.unlink()
    elif p.is_dir():
        shutil.rmtree(p)
installer = Path('/home/administrator/install.sh')
if installer.is_file() and 'cloudpanel' in installer.read_text().lower():
    installer.unlink()
PY
ufw --force delete allow 8443/tcp
systemctl daemon-reload
if getent passwd clp >/dev/null; then userdel clp; fi
if getent group clp >/dev/null; then groupdel clp; fi

test "$before_containers" = "$(docker ps --format '{{.Names}} {{.ID}}' | sort)"
for service in giftdock giftdock-backend x-ui a1-user-sync docker; do systemctl is-active --quiet "$service"; done
for port in 8081 8082 8083; do curl -fsS --max-time 15 "http://127.0.0.1:$port/health"; done
for url in http://127.0.0.1:3010/ http://127.0.0.1:13210/signin; do
  test "$(curl -sS --max-time 20 -o /dev/null -w '%{http_code}' "$url")" = 200
done
test ! -e /home/clp
test ! -e /home/mysql
! command -v clpctl
! ss -lntH | awk '{print $4}' | grep -Eq ':(8443|3306|33060|6081|21|11211|6379)$'
after_bytes=$(df -B1 --output=used / | tail -1 | tr -d ' ')
printf '\nUninstall verified. Freed bytes: %s\n' "$((before_bytes-after_bytes))"
REMOTE
