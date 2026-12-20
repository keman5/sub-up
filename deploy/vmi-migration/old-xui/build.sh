#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname "$0")"
stage=/opt/tyvi-xui-restore-20261201
ssh -o BatchMode=yes -o ConnectTimeout=15 tyvi "sudo install -d -m 700 '$stage'; sudo tee '$stage/restore.py' >/dev/null" < restore.py
if [[ ${1:-} == verify ]]; then
  ssh -o BatchMode=yes -o ConnectTimeout=15 tyvi "sudo python3 -B '$stage/restore.py' verify '$stage'" | tee public-verification.json
  exit
fi
ssh -o BatchMode=yes -o ConnectTimeout=15 tyvi "sudo python3 -B '$stage/restore.py' '$stage'" | tee verification.json
