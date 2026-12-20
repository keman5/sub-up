#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname "$0")"
bash -n build.sh
case "${1:-audit}" in
  audit) python3 -B audit.py ;;
  cutover) bash cutover.sh ;;
  cleanup-preseed) ssh -o BatchMode=yes tyvi "sudo -n bash -c 'test -d /opt/tmi-return-preseed-20261201 && test ! -e /opt/tmi-return-preseed-20261201/live-seed-only && rm -rf /opt/tmi-return-preseed-20261201'" ;;
  finish) ssh -o BatchMode=yes vmi 'cat > /opt/tmi-return-20261201/source.sh' < source.sh
          ssh -o BatchMode=yes vmi 'bash /opt/tmi-return-20261201/source.sh finish' ;;
  *) printf 'Usage: build.sh [audit|cutover|finish|cleanup-preseed]\n' >&2; exit 2 ;;
esac
