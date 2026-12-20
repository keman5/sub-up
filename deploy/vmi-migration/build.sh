#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname "$0")"
mode=${1:-all}
tag=${MIGRATION_TAG:-20261130-tyvi-vmi}
[[ "$tag" =~ ^[a-zA-Z0-9-]+$ ]]
stage=/opt/vmi-migration-$tag
opts=(-o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=15 -o ServerAliveCountMax=4)
old() {
  local command
  printf -v command '%q' "$*"
  ssh "${opts[@]}" tyvi "sudo -n bash -c $command"
}
new() { ssh "${opts[@]}" vmi "$@"; }
remote_helper() {
  local side=$1 action=$2
  "$side" "python3 $stage/migrate.py $action $stage"
}
prepare() {
  python3 migrate.py selfcheck
  new 'export DEBIAN_FRONTEND=noninteractive; apt-get update -qq && apt-get install -y --no-install-recommends docker.io docker-compose-v2 rsync socat sqlite3 ufw fail2ban ca-certificates'
  new "install -d -m 700 '$stage'; systemctl enable --now docker; ufw allow 22/tcp; ufw default deny incoming; ufw --force enable"
  old "install -d -m 700 '$stage'"
  old "tee '$stage/migrate.py' >/dev/null" < migrate.py
  new "tee '$stage/migrate.py' >/dev/null" < migrate.py
  old "test -s '$stage/transfer' || ssh-keygen -q -t ed25519 -N '' -C '$tag' -f '$stage/transfer'"
  pub=$(old "cat '$stage/transfer.pub'")
  [[ "$pub" =~ ^ssh-ed25519\ [A-Za-z0-9+/=]+\ $tag$ ]]
  expiry=$(date -u -v+6H +%Y%m%d%H%M%SZ)
  new "grep -Fq ' $tag' /root/.ssh/authorized_keys || printf '%s\n' 'restrict,from=\"38.247.128.121\",expiry-time=\"$expiry\",command=\"/usr/bin/rrsync -wo $stage\" $pub' >> /root/.ssh/authorized_keys"
  new 'cat /etc/ssh/ssh_host_ed25519_key.pub' | sed 's/^/77.216.157.56 /' | old "tee '$stage/known_hosts' >/dev/null"
  old "test -s '$stage/images.tar' || docker save -o '$stage/images.tar' \$(docker inspect -f '{{.Image}}' \$(docker ps -aq) | sort -u)"
  old "bash -s -- '$stage'" <<'REMOTE'
set -eu
cd "$1"
if ! ls cloudflare-warp*.deb >/dev/null 2>&1; then
  version=$(dpkg-query -W -f='${Version}' cloudflare-warp)
  apt-get download "cloudflare-warp=$version"
fi
REMOTE
}
snapshot() { remote_helper old snapshot; }
transfer() {
  old "rsync -az --compress-choice=zstd --compress-level=3 --numeric-ids --partial --info=stats2 --timeout=120 -e 'ssh -i $stage/transfer -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=$stage/known_hosts -o ConnectTimeout=15 -o ServerAliveInterval=15' --exclude=transfer --exclude=transfer.pub --exclude=known_hosts '$stage/' root@77.216.157.56:./"
}
restore() {
  new "tee '$stage/migrate.py' >/dev/null" < migrate.py
  new "dpkg -i '$stage'/cloudflare-warp*.deb || apt-get -y -f install"
  remote_helper new restore
}
verify() {
  new "tee '$stage/migrate.py' >/dev/null" < migrate.py
  remote_helper new verify
}
permissions() {
  new "tee '$stage/migrate.py' >/dev/null" < migrate.py
  remote_helper new permissions
}
cleanup_key() {
  old "tee '$stage/migrate.py' >/dev/null" < migrate.py
  new "sed -i '/ $tag\$/d' /root/.ssh/authorized_keys"
  old "rm -f '$stage/transfer' '$stage/transfer.pub'"
}
case "$mode" in
  all) prepare; snapshot; transfer; restore; verify; cleanup_key ;;
  prepare|snapshot|transfer|restore|verify|permissions|cleanup_key) "$mode" ;;
  *) echo 'Usage: build.sh [all|prepare|snapshot|transfer|restore|verify|permissions|cleanup_key]' >&2; exit 2 ;;
esac
