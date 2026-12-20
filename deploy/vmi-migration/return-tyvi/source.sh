#!/usr/bin/env bash
set -euo pipefail
umask 077
stage=/opt/tmi-return-20261201
stores=(sub2api-postgres sub2api-redis lobehub-postgresql-1 lobehub-redis-1 lobehub-rustfs-1 giftdock-redis)
apps=(sub2api sub2api-ap1 sub2api-3dbooks lobehub-gateway-1 lobehub-lobe-1 a1-user-usage-sync)
case "${1:-}" in
  freeze)
    [[ $(hostname) == vmi3802347 && ! -e $stage/frozen ]] || exit 1
    install -d -m 700 "$stage"
    systemctl stop tmi-return-recover.timer 2>/dev/null || true
    systemd-run --quiet --unit=tmi-return-recover --on-active=30m /bin/bash "$stage/source.sh" recover
    touch "$stage/frozen"
    systemctl stop a1-user-sync giftdock giftdock-backend
    docker stop -t 45 "${apps[@]}" >/dev/null
    python3 - "$stage/migrate.py" > "$stage/counts.json" <<'PY'
import importlib.util,json,sys
spec=importlib.util.spec_from_file_location('m',sys.argv[1]); m=importlib.util.module_from_spec(spec); spec.loader.exec_module(m); print(json.dumps(m.db_counts(),sort_keys=True))
PY
    docker stop -t 45 "${stores[@]}" >/dev/null
    echo 'Source frozen; recovery timer active.'
    ;;
  recover)
    if [[ -f $stage/frozen && ! -f $stage/promoted ]]; then
      docker start "${stores[@]}" >/dev/null
      docker start "${apps[@]}" >/dev/null
      systemctl start giftdock giftdock-backend a1-user-sync
      rm -f "$stage/frozen"
      echo 'Source services recovered.'
    fi
    ;;
  commit)
    test -f "$stage/frozen"
    for n in "${stores[@]}" "${apps[@]}"; do [[ $(docker inspect -f '{{.State.Running}}' "$n") == false ]]; done
    for u in a1-user-sync giftdock giftdock-backend; do ! systemctl is-active --quiet "$u"; done
    touch "$stage/promoted"
    systemctl stop tmi-return-recover.timer
    ;;
  finish)
    test -f "$stage/promoted"
    systemctl disable --now x-ui a1-user-sync giftdock giftdock-backend
    docker stop -t 30 tyvi-caddy >/dev/null
    for n in "${stores[@]}" "${apps[@]}" tyvi-caddy; do docker update --restart=no "$n" >/dev/null; done
    systemctl disable --now warp-docker-proxy warp-svc
    systemctl disable --now docker.service docker.socket
    ;;
  *) echo 'Usage: source.sh freeze|recover|commit|finish' >&2; exit 2;;
esac
