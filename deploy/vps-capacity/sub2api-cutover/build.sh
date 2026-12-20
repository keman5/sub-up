#!/usr/bin/env bash
set -euo pipefail
umask 077

ssh_opts=(-o BatchMode=yes -o ConnectTimeout=12 -o ServerAliveInterval=10 -o ServerAliveCountMax=3)
old() { ssh "${ssh_opts[@]}" 51tokens "$@"; }
new() { ssh "${ssh_opts[@]}" tyvi "$@"; }
tag=${RESUME_CUTOVER:-$(date -u +%Y%m%dT%H%M%SZ)}
[[ "$tag" =~ ^[0-9]{8}T[0-9]{6}Z$ ]]
old_stage=/opt/sub2api-release-backups/cutover-$tag
receive=.sub2api-cutover-$tag
new_stage=/opt/sub2api-cutover-$tag
apps='sub2api sub2api-ap1 sub2api-3dbooks'
stores='sub2api-postgres sub2api-redis'
frozen=0
promoted=0

cleanup() {
  rc=$?
  trap - EXIT
  if (( rc && frozen )); then
    if (( promoted )); then
      new "sudo -n bash '$new_stage/revert.sh'" || true
    fi
    old "docker start $stores >/dev/null && docker start $apps >/dev/null" || true
  fi
  new "sed -i '/ $receive\$/d' ~/.ssh/authorized_keys" || true
  old "unlink '$old_stage/transfer' && unlink '$old_stage/transfer.pub'" || true
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

old "install -d -m 700 '$old_stage'"
pub=$(old "ssh-keygen -q -t ed25519 -N '' -C '$receive' -f '$old_stage/transfer' && cat '$old_stage/transfer.pub'")
[[ "$pub" =~ ^ssh-ed25519\ [A-Za-z0-9+/=]+\ \.sub2api-cutover-[0-9TZ]+$ ]]
new "bash -se -- $receive" <<CONFIG
umask 077
mkdir -p -- "\$HOME/\$1"
test -d "\$HOME/.ssh"
printf '%s\n' 'restrict,from="89.116.220.139",expiry-time="$(date -u -v+3H +%Y%m%d%H%M%SZ)",command="/usr/bin/rrsync -wo -munge /home/administrator/$receive" $pub' >> "\$HOME/.ssh/authorized_keys"
CONFIG
new 'cat /etc/ssh/ssh_host_ed25519_key.pub' |
  sed 's/^/[38.247.128.121]:7035 /' |
  old "cat > '$old_stage/known_hosts'"
transport="ssh -p 7035 -i $old_stage/transfer -o IdentitiesOnly=yes -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=$old_stage/known_hosts -o ConnectTimeout=12 -o ServerAliveInterval=10 -o ServerAliveCountMax=3"
rsync_data() {
  local path=$1 dest=$2
  shift 2
  old "nice -n 10 rsync -rlptz --no-owner --no-group --chmod=Du+rwx,Fu+r --delete --timeout=90 $* -e '$transport' '$path/' 'administrator@38.247.128.121:$dest/'"
}
counts() {
  local on=$1 prefix=$2
  for db in sub2api sub2api_ap1 sub2api_3dbooks; do
    "$on" "$prefix docker exec sub2api-postgres psql -X -v ON_ERROR_STOP=1 -U sub2api -d $db -Atc 'select (select max(id) from usage_logs), (select count(*) from users), (select count(*) from api_keys), (select count(*) from accounts), (select count(*) from payment_orders)'"
  done
}

data=/opt/sub2api-deploy
if [[ -z ${RESUME_CUTOVER:-} ]]; then
  echo 'Seeding target while source stays online'
  rsync_data "$data/postgres_data" postgres_data --exclude=pg_wal/ --exclude=postmaster.pid --exclude=postmaster.opts || {
    rc=$?; [[ $rc == 24 ]] || exit "$rc"
  }
else
  new "test -s '$receive/postgres_data/global/pg_control'"
fi

new "sudo -n install -d -m 700 $new_stage"
new "sudo -n tee $new_stage/revert.sh >/dev/null" <<'REMOTE'
#!/usr/bin/env bash
set -euo pipefail
stage=$(dirname -- "$0")
cd /opt/sub2api-deploy
systemctl stop a1-user-sync.service
docker stop sub2api sub2api-ap1 sub2api-3dbooks a1-user-usage-sync sub2api-postgres sub2api-redis >/dev/null
for dir in postgres_data redis_data; do
  if [[ -d "$stage/before/$dir" ]]; then
    if [[ -d "$dir" ]]; then mv -T "$dir" "$stage/$dir.failed"; fi
    mv -T "$stage/before/$dir" "$dir"
  fi
done
docker start sub2api-postgres sub2api-redis >/dev/null
docker start sub2api sub2api-ap1 sub2api-3dbooks a1-user-usage-sync >/dev/null
systemctl start a1-user-sync.service
REMOTE

echo 'Freezing source writes for the final copy'
frozen=1
old "docker stop -t 90 $apps"
counts old '' | tee /dev/stderr > /tmp/sub2api-cutover-counts-$tag
old 'docker exec -e REDISCLI_AUTH= sub2api-redis redis-cli --no-auth-warning SAVE | grep -Fx OK'
old 'docker stop -t 60 sub2api-postgres && test "$(docker inspect -f "{{.State.ExitCode}}" sub2api-postgres)" = 0'
rsync_data "$data/postgres_data" postgres_data --checksum
rsync_data "$data/redis_data" redis_data --checksum
echo 'Final database and Redis copies complete'

promoted=1
new "sudo -n bash -se -- $new_stage $receive" <<'REMOTE'
set -euo pipefail
stage=$1
receive="/home/administrator/$2"
cd /opt/sub2api-deploy
test -s "$receive/postgres_data/global/pg_control"
test ! -e "$receive/postgres_data/postmaster.pid"
test -s "$receive/redis_data/dump.rdb"
test -z "$(find "$receive" -type l -print -quit)"
install -d -m 700 "$stage/before"
for dir in postgres_data redis_data; do
  cp -a "$receive/$dir" "$stage/"
done
chown -R 70:70 "$stage/postgres_data"
chown 70:0 "$stage/postgres_data"
chmod 700 "$stage/postgres_data"
chown -R 0:0 "$stage/redis_data"
systemctl stop a1-user-sync.service
docker stop -t 45 sub2api sub2api-ap1 sub2api-3dbooks a1-user-usage-sync >/dev/null
docker exec -e REDISCLI_AUTH= sub2api-redis redis-cli --no-auth-warning SAVE | grep -Fx OK
docker stop -t 60 sub2api-postgres >/dev/null
docker stop -t 2 sub2api-redis >/dev/null
for dir in postgres_data redis_data; do
  mv -T "$dir" "$stage/before/$dir"
  mv -T "$stage/$dir" "$dir"
done
docker start sub2api-postgres sub2api-redis >/dev/null
for ((i=0; i<30; i++)); do
  if docker exec sub2api-postgres pg_isready -U sub2api -h 127.0.0.1 -d sub2api >/dev/null; then break; fi
  sleep 1
done
docker exec sub2api-postgres pg_isready -U sub2api -h 127.0.0.1 -d sub2api
REMOTE
counts new 'sudo -n' | diff "/tmp/sub2api-cutover-counts-$tag" -
unlink "/tmp/sub2api-cutover-counts-$tag"

new "sudo -n docker start $apps"
for domain in api.upit.top ap1.upit.top api.3dbooks.top; do
  new "curl --noproxy '*' -kfSs --retry 12 --retry-all-errors --retry-delay 2 --max-time 5 --resolve '$domain:443:127.0.0.1' 'https://$domain/health' && echo"
done
new 'sudo -n docker start a1-user-usage-sync >/dev/null && sudo -n systemctl start a1-user-sync.service'
printf 'Old writers paused. Target ready for DNS cutover. Target rollback data at %s/before\n' "$new_stage"
