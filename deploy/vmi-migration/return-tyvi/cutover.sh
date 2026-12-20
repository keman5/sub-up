#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname "$0")"
source_stage=/opt/tmi-return-20261201
target_stage=/opt/tmi-return-delta-20261201
opts=(-o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=15 -o ServerAliveCountMax=4)
tyvi() { local quoted; printf -v quoted '%q' "$*"; ssh "${opts[@]}" tyvi "sudo -n bash -c $quoted"; }
vmi() { ssh "${opts[@]}" vmi "$@"; }
committed=0
frozen=0
cleanup() {
  rc=$?
  trap - EXIT
  if (( rc != 0 && frozen && ! committed )); then
    if vmi "test -e '$source_stage/promoted'"; then
      echo 'Source is committed; preserving target for recovery.' >&2
      exit "$rc"
    fi
    tyvi "bash '$target_stage/target.sh' rollback" || true
    vmi "bash '$source_stage/source.sh' recover" || true
  fi
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
for f in source.sh target.sh sync-seed.sh cutover.sh; do bash -n "$f"; done
vmi "test \$(hostname) = vmi3802347 && test ! -e '$source_stage/frozen' && install -d -m 700 '$source_stage'; cat > '$source_stage/source.sh'" < source.sh
vmi "cat > '$source_stage/migrate.py'" < ../migrate.py
tyvi "test \$(hostname) = vps-tyvi && test -f '$target_stage/live-seed-only' && test ! -e /opt/tmi-return-old-tyvi-20261201-r2; cat > '$target_stage/target.sh'" < target.sh
tyvi "cat > '$target_stage/migrate.py'" < ../migrate.py
frozen=1
vmi "bash '$source_stage/source.sh' freeze"
bash sync-seed.sh
vmi "cat '$source_stage/counts.json'" | tyvi "cat > '$target_stage/counts.json'"
tyvi "bash '$target_stage/target.sh' apply"
vmi "bash '$source_stage/source.sh' commit"
committed=1
tyvi "bash '$target_stage/target.sh' start"
printf 'Tyvi services running; source applications remain stopped. DNS has not been changed.\n'
