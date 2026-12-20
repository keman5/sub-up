#!/usr/bin/env bash
set -euo pipefail

ssh -o BatchMode=yes -o ConnectTimeout=15 51tokens 'bash -se' <<'REMOTE'
set -euo pipefail
exec 9>/run/lock/vps-luke-kol-web.lock
flock -n 9
stage=$(mktemp -d /opt/cf-origin-ssl/.kol-web.XXXXXX)
trap 'rm -rf -- "$stage"' EXIT
entry=/opt/cf-origin-ssl/Caddyfile
domain=kol-web.upit.top
shell=/usr/local/bin/luke-shell
unit=/etc/systemd/system/luke-kol-web.service

test "$(getent passwd luke | cut -d: -f6-7)" = "/home/luke:$shell"
test "$(docker inspect -f '{{.HostConfig.NetworkMode}}' cf-origin-ssl)" = host
if [[ ! -x /usr/bin/luke-caddy ]]; then
  docker cp cf-origin-ssl:/usr/bin/caddy "$stage/caddy"
  install -m 755 "$stage/caddy" /usr/bin/luke-caddy
fi
if [[ ! -x /usr/lib/luke-runit/runsvdir || ! -x /usr/lib/luke-runit/runsv || ! -x /usr/bin/luke-sv ]]; then
  chmod 755 "$stage"
  install -d -m 700 -o _apt "$stage/download"
  (cd "$stage/download" && runuser -u _apt -- apt-get download runit)
  dpkg-deb -x "$stage"/download/runit_*.deb "$stage/runit"
  install -d -m 755 /usr/lib/luke-runit
  install -m 755 "$stage/runit/usr/bin/runsv" "$stage/runit/usr/bin/runsvdir" /usr/lib/luke-runit/
  install -m 755 "$stage/runit/usr/bin/sv" /usr/bin/luke-sv
fi

cat > "$stage/luke-site" <<'CLI'
#!/bin/bash
set -euo pipefail
site=/home/luke/kol-web
case "${1:-}" in
  start|stop|restart|status)
    exec -a sv /usr/bin/luke-sv -w 10 "$1" "$site/service"
    ;;
  reload)
    cd "$site"
    exec /usr/bin/luke-caddy reload --address "unix/$site/admin.sock" --config Caddyfile --adapter caddyfile
    ;;
  *)
    printf '%s\n' 'Usage: luke-site start|stop|restart|status|reload' >&2
    exit 2
    ;;
esac
CLI
install -m 755 "$stage/luke-site" /usr/bin/luke-site

cat > "$stage/luke-app" <<'CLI'
#!/bin/bash
set -euo pipefail
if [[ $# != 2 || ! $1 =~ ^(start|stop|restart|status)$ || ! $2 =~ ^[a-zA-Z0-9][a-zA-Z0-9_-]*$ || $2 == caddy ]]; then
  printf '%s\n' 'Usage: luke-app start|stop|restart|status APP' >&2
  exit 2
fi
exec -a sv /usr/bin/luke-sv -w 10 "$1" "/home/luke/kol-web/services/$2"
CLI
install -m 755 "$stage/luke-app" /usr/bin/luke-app

runuser -u luke -- "$shell" -c '
  set -eu
  umask 077
  mkdir -p /home/luke/kol-web/public
  config=/home/luke/kol-web/Caddyfile
  if [ ! -e "$config" ]; then
    set -C
    cat > "$config"
  elif cmp -s "$config" <(sed "s|^http://:4319 {|http://127.0.0.1:4319 {|" <&0); then
    sed -i "s|^http://127.0.0.1:4319 {|http://:4319 {|" "$config"
  fi
  if [ ! -e /home/luke/kol-web/public/index.html ]; then
    (set -C; printf "%s\n" "kol-web is ready" > /home/luke/kol-web/public/index.html)
  fi
' 9>&- <<'CADDY'
{
    admin unix//home/luke/kol-web/admin.sock
    auto_https off
}

http://:4319 {
    bind 127.0.0.1
    root * /home/luke/kol-web/public
    file_server
}
CADDY

runuser -u luke -- "$shell" -c '
  set -eu
  mkdir -p /home/luke/kol-web/service /home/luke/kol-web/services
  link=/home/luke/kol-web/services/caddy
  if [ ! -e "$link" ] && [ ! -L "$link" ]; then
    ln -s ../service "$link"
  fi
  test "$link" -ef /home/luke/kol-web/service
  run=/home/luke/kol-web/service/run
  if [ ! -e "$run" ]; then
    (set -C; cat > "$run")
    chmod 700 "$run"
  fi
' 9>&- <<'RUN'
#!/bin/bash
exec luke-caddy run --config /home/luke/kol-web/Caddyfile --adapter caddyfile
RUN

cat > "$stage/luke-kol-web.service" <<'UNIT'
[Unit]
Description=Luke's isolated Caddy and backend services

[Service]
User=luke
Group=luke
PrivateNetwork=yes
UMask=0077
Restart=always
RestartSec=3
MemoryMax=384M
TasksMax=64
ExecStart=/usr/bin/bwrap --unshare-all --unshare-user --share-net --disable-userns \
    --cap-drop ALL --die-with-parent --clearenv --setenv HOME /home/luke \
    --setenv USER luke --setenv LOGNAME luke --setenv LANG C.UTF-8 \
    --setenv PATH /usr/lib/luke-runit:/usr/bin:/bin \
    --ro-bind /usr/bin /usr/bin --ro-bind /usr/lib /usr/lib --ro-bind /usr/share /usr/share \
    --ro-bind /usr/lib64 /usr/lib64 --symlink usr/bin /bin --symlink usr/lib /lib \
    --symlink usr/lib64 /lib64 --bind /home/luke /home/luke \
    --dev /dev --proc /proc --tmpfs /tmp --chdir /home/luke/kol-web \
    -- /usr/lib/luke-runit/runsvdir /home/luke/kol-web/services

[Install]
WantedBy=multi-user.target
UNIT

cat > "$stage/luke-kol-bridge.service" <<'UNIT'
[Unit]
Description=Forward HTTP to Luke's isolated kol-web Caddy
Requires=luke-kol-web.service
After=luke-kol-web.service
JoinsNamespaceOf=luke-kol-web.service

[Service]
DynamicUser=yes
PrivateNetwork=yes
ExecStart=/usr/lib/systemd/systemd-socket-proxyd 127.0.0.1:4319
UNIT

cat > "$stage/luke-kol-bridge.socket" <<'UNIT'
[Unit]
Description=Local HTTP socket for Luke's kol-web site

[Socket]
ListenStream=127.0.0.1:4319

[Install]
WantedBy=sockets.target
UNIT

systemd-analyze verify "$stage"/luke-kol-*
restart_web=0
if systemctl is-active --quiet luke-kol-web.service && ! cmp -s "$unit" "$stage/luke-kol-web.service"; then
  restart_web=1
fi
install -m 644 "$stage"/luke-kol-* /etc/systemd/system/
systemctl daemon-reload
if (( restart_web )); then
  systemctl stop luke-kol-bridge.socket luke-kol-bridge.service
  systemctl restart luke-kol-web.service
fi
systemctl enable --now luke-kol-web.service luke-kol-bridge.socket

# An authenticated or path-only site can legitimately return 401 or 404 at its root.
code=$(curl --silent --show-error --retry 5 --retry-all-errors --max-time 4 \
  -H "Host: $domain" -o /dev/null -w '%{http_code}' http://127.0.0.1:4319/)
[[ "$code" == [234][0-9][0-9] ]]
runuser -u luke -- "$shell" -c 'luke-site status && luke-site reload' 9>&- </dev/null
systemctl is-active --quiet luke-kol-web.service
systemctl is-active --quiet luke-kol-bridge.socket
test "$(ss -Hln4t 'sport = :4319' | awk '{print $4}')" = 127.0.0.1:4319
test -z "$(ss -Hln6t 'sport = :4319')"

if grep -Fxq '# luke-kol-web' "$entry"; then
  # Confirm the DNS-verified replacement is live before retiring the old route.
  code=$(curl -sS --resolve "$domain:443:127.0.0.1" --max-time 8 -o /dev/null -w '%{http_code}' "https://$domain/")
  [[ "$code" == [234][0-9][0-9] ]]
  grep -Fxq "$domain {" /opt/cf-origin-ssl/luke-domains.caddy
  exec 8>/run/lock/luke-domains.lock
  flock -w 10 8
  original_hash=$(sha256sum "$entry")
  candidate=$(mktemp /opt/cf-origin-ssl/.kol-web-cutover.XXXXXX)
  trap 'rm -f -- "$candidate"; rm -rf -- "$stage"' EXIT
  cp -p "$entry" "$candidate"
  cat > "$stage/legacy" <<'CADDY'

# luke-kol-web
kol-web.workmn.com {
    reverse_proxy 127.0.0.1:4319
}

http://kol-web.workmn.com {
    redir https://kol-web.workmn.com{uri} permanent
}
CADDY
  python3 - "$candidate" "$stage/legacy" <<'PYTHON'
from pathlib import Path
import sys

candidate, legacy = map(Path, sys.argv[1:])
original, old_route = candidate.read_bytes(), legacy.read_bytes()
assert original.count(old_route) == 1, 'Legacy route has changed, review before removing it'
candidate.write_bytes(original.replace(old_route, b'', 1))
PYTHON
  docker exec cf-origin-ssl caddy validate --config "/etc/caddy/${candidate##*/}" --adapter caddyfile
  test "$original_hash" = "$(sha256sum "$entry")"
  backup=$(mktemp /opt/cf-origin-ssl/backups/Caddyfile.kol-web.XXXXXX)
  cp -p "$entry" "$backup"
  mv -T "$candidate" "$entry"
  if ! docker exec cf-origin-ssl caddy reload --config /etc/caddy/Caddyfile --adapter caddyfile; then
    cp -p "$backup" "$stage/restore"
    mv -T "$stage/restore" "$entry"
    exit 1
  fi
fi
curl -sSI --max-time 5 -H "Host: $domain" http://127.0.0.1/ |
  tr -d '\r' | grep -iFx "location: https://$domain/"
REMOTE
