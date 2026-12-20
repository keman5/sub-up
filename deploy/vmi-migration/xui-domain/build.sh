#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname "$0")"
if [[ ${1:-} == publish-client ]]; then
  [[ ${2:-} =~ ^[a-zA-Z0-9_-]+$ ]]
  stage=$(ssh -o BatchMode=yes vmi 'umask 077; mktemp -d /opt/xui-publish-client.XXXXXX')
  [[ $stage == /opt/xui-publish-client.* ]]
  scp -q publish-client.py configure.py verify-live.py "vmi:$stage/"
  ssh -o BatchMode=yes vmi "umask 077; python3 -B '$stage/publish-client.py' '$stage' '$2'"
  ssh -o BatchMode=yes vmi "python3 -B '$stage/verify-live.py' public" | tee verification-live.json
  exit
fi
if [[ ${1:-} == live ]]; then
  stage=/opt/vmi-activation-20261201-r3
  python3 -B configure.py selfcheck
  scp -q configure.py verify-live.py "vmi:$stage/"
  ssh -o BatchMode=yes vmi "python3 -B '$stage/configure.py' live '$stage' && python3 -B '$stage/verify-live.py' public" | tee verification-live.json
  exit
fi
stage=/opt/vmi-migration-20261130-tyvi-vmi
python3 -B configure.py selfcheck
ssh -o BatchMode=yes -o ConnectTimeout=15 vmi "tee '$stage/migrate.py' >/dev/null" < ../migrate.py
ssh -o BatchMode=yes -o ConnectTimeout=15 vmi "tee '$stage/xui-domain.py' >/dev/null" < configure.py
ssh -o BatchMode=yes -o ConnectTimeout=15 vmi "python3 '$stage/xui-domain.py' apply '$stage' && python3 '$stage/xui-domain.py' verify '$stage'"
scp -q -o BatchMode=yes "vmi:$stage/xui-domain-verification.json" verification.json
