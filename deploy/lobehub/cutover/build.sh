#!/usr/bin/env bash
set -euo pipefail
umask 077
ssh_options=(-o BatchMode=yes -o ConnectTimeout=12 -o ServerAliveInterval=10 -o ServerAliveCountMax=3)
source_ssh() { ssh "${ssh_options[@]}" 51tokens "$@"; }
target_ssh() { ssh "${ssh_options[@]}" tyvi "sudo -n $*"; }
tag=$(date -u +%Y%m%dT%H%M%SZ)
stage=$(mktemp -d)
source_stage=/opt/lobehub/cutover-$tag
receive_stage=.lobehub-cutover-$tag
frozen=0
target_changed=0
cleanup() {
  rc=$?
  trap - EXIT
  if (( rc != 0 && frozen )); then
    if (( target_changed )); then
      target_ssh 'bash -c "cd /opt/lobehub && docker compose stop && mv -T compose.override.yaml compose.cutover.failed.yaml && docker compose up -d --no-build postgresql redis rustfs"' || true
    fi
    source_ssh 'cd /opt/lobehub && docker compose up -d --no-build --wait --wait-timeout 150' || true
  fi
  if [[ -f "$stage/public-key" ]]; then
    ssh "${ssh_options[@]}" tyvi "bash -s -- $receive_stage" <<'CLEAN' || true
set -eu
exec 8>>"$HOME/.ssh/lobehub-migration.lock"
flock 8
sed -i "/ $1\$/d" "$HOME/.ssh/authorized_keys"
rm -rf -- "$HOME/$1"
CLEAN
    source_ssh "rm -rf -- $source_stage" || true
  fi
  rm -rf -- "$stage"
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

for side in source_ssh target_ssh; do
  "$side" 'bash -c "cd /opt/lobehub && test ! -e compose.override.yaml && sha256sum .env gateway-* && docker compose config --images | sort"' > "$stage/$side"
done
cmp "$stage/source_ssh" "$stage/target_ssh"
target_ssh 'bash -se' <<'REMOTE'
cd /opt/lobehub
test -z "$(docker compose ps --status running -q lobe gateway)"
grep -Fq '19001:9000' compose.yaml
test "$(df -Pm /opt | awk 'NR==2 {print $4}')" -gt 2048
REMOTE

source_ssh "umask 077; mkdir -- $source_stage && ssh-keygen -q -t ed25519 -N '' -C $receive_stage -f $source_stage/transfer && cat $source_stage/transfer.pub" > "$stage/public-key"
pub=$(cat "$stage/public-key")
[[ "$pub" =~ ^ssh-ed25519\ [A-Za-z0-9+/=]+\ \.lobehub-cutover-[0-9TZ]+$ ]]
ssh "${ssh_options[@]}" tyvi "bash -se -- $receive_stage" <<CONFIG
umask 077
mkdir -- "\$HOME/\$1"
exec 8>>"\$HOME/.ssh/lobehub-migration.lock"
flock 8
printf '%s\n' 'restrict,from="89.116.220.139",expiry-time="$(date -u -v+1H +%Y%m%d%H%M%SZ)",command="cat > \$HOME/$receive_stage/volumes.tar.gz" $pub' >> "\$HOME/.ssh/authorized_keys"
CONFIG
ssh "${ssh_options[@]}" tyvi 'cat /etc/ssh/ssh_host_ed25519_key.pub' |
  sed 's/^/[38.247.128.121]:7035 /' |
  source_ssh "cat > $source_stage/known_hosts"
push="ssh -T -p 7035 -i $source_stage/transfer -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=$source_stage/known_hosts -o ConnectTimeout=10 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 administrator@38.247.128.121"
source_ssh "printf ready | $push"
test "$(ssh "${ssh_options[@]}" tyvi "cat $receive_stage/volumes.tar.gz")" = ready

counts_sql='select (select count(*) from users), (select count(*) from messages), (select count(*) from files), (select count(*) from topics)'
frozen=1
source_ssh 'cd /opt/lobehub && docker compose stop lobe gateway'
source_ssh "cd /opt/lobehub && docker compose exec -T postgresql psql -U postgres -d lobechat -Atc '$counts_sql'" > "$stage/source-counts"
source_ssh 'cd /opt/lobehub && docker compose stop && test -z "$(docker compose ps --status running -q)"'
source_ssh "bash -o pipefail -c 'tar --numeric-owner -C /var/lib/docker/volumes -cf - lobehub_postgres-data/_data lobehub_redis-data/_data lobehub_rustfs-data/_data | gzip -1 > $source_stage/volumes.tar.gz'"
digest=$(source_ssh "sha256sum $source_stage/volumes.tar.gz" | awk '{print $1}')
source_ssh "$push < $source_stage/volumes.tar.gz"
target_ssh "install -d -m 700 /opt/lobehub/cutover-$tag"
target_ssh "install -m 600 /home/administrator/$receive_stage/volumes.tar.gz /opt/lobehub/cutover-$tag/volumes.tar.gz"
target_ssh "bash -se -- $tag $digest" <<'REMOTE'
set -euo pipefail
cd /opt/lobehub
umask 077
tag=$1
stage=cutover-$tag
printf '%s  %s\n' "$2" "$stage/volumes.tar.gz" | sha256sum -c -
tar --numeric-owner -xzf "$stage/volumes.tar.gz" -C "$stage"
{
  printf 'volumes:\n'
  for volume in postgres-data redis-data rustfs-data; do
    name="lobehub_cutover_${tag}_$volume"
    ! docker volume inspect "$name" >/dev/null 2>&1
    docker volume create --label lobehub.cutover="$tag" "$name" >/dev/null
    dest=$(docker volume inspect -f '{{.Mountpoint}}' "$name")
    cp -a "$stage/lobehub_$volume/_data/." "$dest/"
    chown --reference="$stage/lobehub_$volume/_data" "$dest"
    chmod --reference="$stage/lobehub_$volume/_data" "$dest"
    printf '  %s:\n    name: %s\n' "$volume" "$name"
  done
} > "$stage/compose.override.yaml"
docker compose -f compose.yaml -f "$stage/compose.override.yaml" config --quiet
REMOTE
target_changed=1
target_ssh "install -m 600 /opt/lobehub/cutover-$tag/compose.override.yaml /opt/lobehub/compose.override.yaml"
target_ssh "bash -se -- $tag" <<'REMOTE'
set -euo pipefail
cd /opt/lobehub
docker compose up -d --no-build --wait --wait-timeout 160
for port in 18787 18788 19001; do
  curl --noproxy '*' -fsS --retry 4 --retry-all-errors --retry-delay 1 --max-time 4 "http://127.0.0.1:$port/health" >/dev/null
done
curl --noproxy '*' -kfsS --retry 12 --retry-all-errors --retry-delay 2 --max-time 5 \
  --resolve lobe.upit.top:443:127.0.0.1 https://lobe.upit.top/signin >/dev/null
REMOTE
target_ssh "bash -c \"cd /opt/lobehub && docker compose exec -T postgresql psql -U postgres -d lobechat -Atc '$counts_sql'\"" > "$stage/target-counts"
cmp "$stage/source-counts" "$stage/target-counts"
printf 'Verified users|messages|files|topics: %s\n' "$(cat "$stage/target-counts")"
printf 'New origin ready, old containers stopped. Recovery snapshot: /opt/lobehub/cutover-%s\n' "$tag"
