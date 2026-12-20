#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname "$0")"
if [[ ${1:-} == verify ]]; then
  python3 -B verify.py
  exit
fi
stage=/opt/vmi-dns-cutover-20261201
ssh -o BatchMode=yes -o ConnectTimeout=15 vmi "install -d -m 700 '$stage'; tee '$stage/prepare.py' >/dev/null" < prepare.py
ssh -o BatchMode=yes -o ConnectTimeout=15 vmi "python3 -B '$stage/prepare.py' '$stage'" | tee origin-readiness.json
