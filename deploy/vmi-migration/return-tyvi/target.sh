#!/usr/bin/env bash
set -euo pipefail
umask 077
stage=/opt/tmi-return-delta-20261201
backup=/opt/tmi-return-old-tyvi-20261201-r2
stores=(sub2api-postgres sub2api-redis lobehub-postgresql-1 lobehub-redis-1 lobehub-rustfs-1 giftdock-redis)
apps=(sub2api sub2api-ap1 sub2api-3dbooks lobehub-gateway-1 lobehub-lobe-1 a1-user-usage-sync)
paths=(/opt/sub2api-deploy/data /opt/sub2api-deploy/postgres_data /opt/sub2api-deploy/redis_data /opt/sub2api-ap1-deploy/data /opt/sub2api-retired/sub2api-3dbooks-deploy-20260918151421/data /opt/giftdock/shared /var/lib/docker/volumes/lobehub_cutover_20261128T152259Z_postgres-data/_data /var/lib/docker/volumes/lobehub_cutover_20261128T152259Z_redis-data/_data /var/lib/docker/volumes/lobehub_cutover_20261128T152259Z_rustfs-data/_data)
case "${1:-}" in
  apply)
    [[ $(hostname) == vps-tyvi && -f $stage/live-seed-only && ! -e $backup ]] || exit 1
    for n in "${stores[@]}" "${apps[@]}"; do [[ $(docker inspect -f '{{.State.Running}}' "$n") == false ]]; done
    install -d -m 700 "$backup"
    for path in "${paths[@]}"; do
      test -d "$path" && test -d "$stage/root$path"
      mkdir -p "$backup$(dirname "$path")"
      mv "$path" "$backup$path"
      mv "$stage/root$path" "$path"
    done
    find /opt/giftdock/shared -uid 999 -exec chown -h giftdock {} +
    find /opt/giftdock/shared -gid 986 -exec chgrp -h giftdock {} +
    systemctl stop tyvi-vmi-tunnel
    docker start "${stores[@]}" >/dev/null
    for pair in 'sub2api-postgres sub2api' 'lobehub-postgresql-1 postgres'; do
      read -r name user <<< "$pair"
      ready=0
      for _ in {1..60}; do if docker exec "$name" pg_isready -U "$user" >/dev/null 2>&1; then ready=1; break; fi; sleep 1; done
      test "$ready" = 1
    done
    python3 - "$stage/migrate.py" "$stage/counts.json" <<'PY'
import importlib.util,json,sys
spec=importlib.util.spec_from_file_location('m',sys.argv[1]); m=importlib.util.module_from_spec(spec); spec.loader.exec_module(m)
assert m.db_counts()==json.load(open(sys.argv[2])), 'Database counts differ from source'
PY
    python3 - <<'PYSQL'
import pathlib,sqlite3
for f in pathlib.Path('/opt/giftdock/shared').rglob('*.db'):
    with sqlite3.connect('file:'+str(f)+'?mode=ro',uri=True) as db:
        assert db.execute('pragma integrity_check').fetchone()[0]=='ok', 'GiftDock SQLite integrity failed'
PYSQL
    touch "$stage/stores-verified"
    ;;
  rollback)
    [[ ! -f $stage/apps-verified ]] || { echo 'Applications have run; rollback requires fresh data reconciliation' >&2; exit 1; }
    docker stop -t 30 "${stores[@]}" >/dev/null 2>&1 || true
    for ((i=${#paths[@]}-1;i>=0;i--)); do
      path=${paths[i]}
      if [ -d "$backup$path" ]; then
        if [ -e "$path" ]; then mkdir -p "$stage/root$(dirname "$path")"; mv "$path" "$stage/root$path"; fi
        mv "$backup$path" "$path"
      fi
    done
    rm -f "$stage/stores-verified"
    systemctl start tyvi-vmi-tunnel
    ;;
  repair-rustfs)
    docker stop -t 30 lobehub-rustfs-1 >/dev/null
    docker network connect --alias rustfs lobehub_default lobehub-rustfs-1
    docker start lobehub-rustfs-1 >/dev/null
    curl --noproxy '*' -fsS --retry 20 --retry-all-errors --retry-delay 2 --max-time 5 -o /dev/null http://127.0.0.1:19001/health
    ;;
  start)
    test -f "$stage/stores-verified"
    systemctl disable --now tyvi-vmi-tunnel
    docker start "${apps[@]}" >/dev/null
    systemctl reset-failed giftdock giftdock-backend || true
    systemctl start giftdock giftdock-backend a1-user-sync
    for url in http://127.0.0.1:8081/health http://127.0.0.1:8082/health http://127.0.0.1:8083/health http://127.0.0.1:3010/ http://127.0.0.1:13210/signin http://127.0.0.1:18787/health http://127.0.0.1:19001/health; do
      curl --noproxy '*' -fsS --retry 20 --retry-all-errors --retry-delay 2 --max-time 5 -o /dev/null "$url"
    done
    for n in "${stores[@]}" "${apps[@]}"; do docker update --restart=unless-stopped "$n" >/dev/null; done
    systemctl enable a1-user-sync giftdock giftdock-backend >/dev/null
    touch "$stage/apps-verified"
    ;;
  *) echo 'Usage: target.sh apply|rollback|start' >&2; exit 2;;
esac
