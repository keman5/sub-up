#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "$0")"
bash -n build.sh
python3 -B - <<'TEST'
from reconcile import approved, DOMAIN, PUBLIC_IP, routes

assert DOMAIN.fullmatch('app.example.com')
for invalid in ('*.example.com', 'x\n{', '127.0.0.1', 'bad-.example.com'):
    assert not DOMAIN.fullmatch(invalid)
lookup = {('app.example.com', 1): {PUBLIC_IP},
          ('_luke-verify.app.example.com', 16): {'"luke-proof"'}}
assert approved('app.example.com', 'luke-proof', lambda n, t: lookup[n, t])
lookup['_luke-verify.app.example.com', 16] = {'luke-proof'}
assert approved('app.example.com', 'luke-proof', lambda n, t: lookup[n, t])
assert not approved('app.example.com', 'incorrect', lambda n, t: lookup[n, t])
lookup['app.example.com', 1] = {'192.0.2.1'}
assert not approved('app.example.com', 'luke-proof', lambda n, t: lookup[n, t])
assert 'reverse_proxy 127.0.0.1:4319' in routes(['app.example.com'])
TEST

ssh_args=(-o BatchMode=yes -o ConnectTimeout=15)
stage=$(ssh "${ssh_args[@]}" 51tokens 'mktemp -d /run/luke-domains-deploy.XXXXXX')
[[ "$stage" =~ ^/run/luke-domains-deploy\.[a-zA-Z0-9]+$ ]]
trap 'ssh "${ssh_args[@]}" 51tokens "rm -rf -- $stage"' EXIT
scp "${ssh_args[@]}" reconcile.py "51tokens:$stage/"
ssh "${ssh_args[@]}" 51tokens "bash -se -- $stage" <<'REMOTE'
set -euo pipefail
stage=$1
edge=/opt/cf-origin-ssl
main=$edge/Caddyfile
public=/usr/share/luke-domains
exec 9>/run/lock/luke-domains.lock
flock -n 9
install -d -m 755 "$public" /usr/local/libexec/luke-domains
install -m 644 "$stage/reconcile.py" /usr/local/libexec/luke-domains/reconcile.py
if [[ ! -s "$public/dns-proof" ]]; then
  printf 'luke-%s\n' "$(openssl rand -hex 16)" > "$public/dns-proof"
fi
chmod 644 "$public/dns-proof"
touch "$public/status"
chmod 644 "$public/status"
runuser -u luke -- /usr/local/bin/luke-shell -c '
  umask 077
  path=/home/luke/kol-web/domains.txt
  if [ ! -e "$path" ] && [ ! -L "$path" ]; then
    (set -C; printf "%s\n" "# One public domain per line." > "$path")
  fi
' 9>&- </dev/null

if [[ ! -e "$edge/luke-domains.caddy" ]]; then
  printf '# Managed by luke-domains.\n\n' > "$edge/luke-domains.caddy"
fi
if ! grep -Fxq 'import luke-domains.caddy' "$main"; then
  candidate=$(mktemp "$edge/.luke-import.XXXXXX")
  trap 'rm -f -- "$candidate"' EXIT
  old_hash=$(sha256sum "$main")
  cp -p "$main" "$candidate"
  printf '\nimport luke-domains.caddy\n' >> "$candidate"
  docker exec cf-origin-ssl caddy validate --config "/etc/caddy/${candidate##*/}" --adapter caddyfile
  test "$old_hash" = "$(sha256sum "$main")"
  backup=$(mktemp "$edge/backups/Caddyfile.luke-domains.XXXXXX")
  cp -p "$main" "$backup"
  mv -T "$candidate" "$main"
  if ! docker exec cf-origin-ssl caddy reload --config /etc/caddy/Caddyfile --adapter caddyfile; then
    cp -p "$backup" "$candidate"
    mv -T "$candidate" "$main"
    exit 1
  fi
fi

cat > "$stage/luke-domains.service" <<'UNIT'
[Unit]
Description=Verify Luke's public domains and reconcile Caddy routes
After=docker.service network-online.target

[Service]
Type=oneshot
UMask=0022
TimeoutStartSec=90s
ExecStart=/usr/bin/python3 -I /usr/local/libexec/luke-domains/reconcile.py
UNIT
cat > "$stage/luke-domains.timer" <<'UNIT'
[Unit]
Description=Check Luke's public domain list every minute

[Timer]
OnBootSec=1min
OnUnitInactiveSec=1min
AccuracySec=5s

[Install]
WantedBy=timers.target
UNIT
systemd-analyze verify "$stage"/luke-domains.{service,timer}
install -m 644 "$stage"/luke-domains.{service,timer} /etc/systemd/system/
systemctl daemon-reload
flock -u 9
systemctl enable --now luke-domains.timer
systemctl start luke-domains.service
systemctl is-active luke-domains.timer
runuser -u luke -- /usr/local/bin/luke-shell -c 'test -w /home/luke/kol-web/domains.txt && test -r /usr/share/luke-domains/dns-proof && test ! -w /usr/share/luke-domains/dns-proof' </dev/null
REMOTE
