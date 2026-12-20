#!/usr/bin/env bash
set -euo pipefail
umask 077
stage=/opt/tmi-return-delta-20261201
key_tag=tmi-return-delta-20261201
opts=(-o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=15 -o ServerAliveCountMax=4)
tyvi() { local quoted; printf -v quoted '%q' "$*"; ssh "${opts[@]}" tyvi "sudo -n bash -c $quoted"; }
vmi() { ssh "${opts[@]}" vmi "$@"; }
cleanup() {
  rc=$?
  trap - EXIT
  vmi "sed -i '/ $key_tag\$/d' /root/.ssh/authorized_keys" || true
  tyvi "rm -f '$stage/transfer' '$stage/transfer.pub' '$stage/known_hosts'" || true
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
tyvi "test -f '$stage/tyvi-seed-only' && test ! -e '$stage/transfer'"
tyvi "ssh-keygen -q -t ed25519 -N '' -C '$key_tag' -f '$stage/transfer'"
pub=$(tyvi "cat '$stage/transfer.pub'")
[[ "$pub" =~ ^ssh-ed25519\ [A-Za-z0-9+/=]+\ tmi-return-delta-20261201$ ]]
expiry=$(date -u -v+6H +%Y%m%d%H%M%SZ)
vmi "printf '%s\n' 'restrict,from=\"38.247.128.121\",expiry-time=\"$expiry\",command=\"/usr/bin/rrsync -ro /\" $pub' >> /root/.ssh/authorized_keys"
vmi 'cat /etc/ssh/ssh_host_ed25519_key.pub' | sed 's/^/77.216.157.56 /' | tyvi "tee '$stage/known_hosts' >/dev/null"
tyvi "bash -s -- '$stage'" <<'REMOTE'
set -euo pipefail
stage=$1
transport="ssh -i $stage/transfer -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=$stage/known_hosts -o ConnectTimeout=15 -o ServerAliveInterval=15"
for path in /opt/sub2api-deploy/data /opt/sub2api-deploy/postgres_data /opt/sub2api-deploy/redis_data /opt/sub2api-ap1-deploy/data /opt/sub2api-retired/sub2api-3dbooks-deploy-20260918151421/data /opt/giftdock/shared /var/lib/docker/volumes/lobehub_cutover_20261128T152259Z_postgres-data/_data /var/lib/docker/volumes/lobehub_cutover_20261128T152259Z_redis-data/_data /var/lib/docker/volumes/lobehub_cutover_20261128T152259Z_rustfs-data/_data; do
  test -d "$stage/root$path"
  printf 'Seeding %s\n' "$path"
  nice -n 19 rsync -az --checksum --delete --numeric-ids --timeout=120 -e "$transport" "root@77.216.157.56:$path/" "$stage/root$path/"
done
touch "$stage/live-seed-only"
printf 'Live delta completed; a stopped-service delta is required.\n'
REMOTE
