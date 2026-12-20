#!/usr/bin/env bash
set -euo pipefail
umask 077
stage=/opt/tmi-return-delta-20261201
ssh -o BatchMode=yes -o ConnectTimeout=15 tyvi "sudo -n bash -s -- '$stage'" <<'REMOTE'
set -euo pipefail
stage=$1
if [ -e "$stage" ]; then echo 'Stage already exists; refusing to overwrite' >&2; exit 1; fi
install -d -m 700 "$stage/root"
for path in /opt/sub2api-deploy/data /opt/sub2api-deploy/postgres_data /opt/sub2api-deploy/redis_data /opt/sub2api-ap1-deploy/data /opt/sub2api-retired/sub2api-3dbooks-deploy-20260918151421/data /opt/giftdock/shared /var/lib/docker/volumes/lobehub_cutover_20261128T152259Z_postgres-data/_data /var/lib/docker/volumes/lobehub_cutover_20261128T152259Z_redis-data/_data /var/lib/docker/volumes/lobehub_cutover_20261128T152259Z_rustfs-data/_data; do
  test -d "$path"
  nice -n 19 cp -a --reflink=auto --parents "$path" "$stage/root/"
done
touch "$stage/tyvi-seed-only"
printf 'Prepared an old local seed. A final stopped-service sync is required.\n'
REMOTE
