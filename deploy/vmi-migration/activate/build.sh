#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname "$0")"
stage=/opt/vmi-activation-${ACTIVATION_TAG:-20261201-r2}
opts=(-o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=15 -o ServerAliveCountMax=4)
old() { local q; printf -v q '%q' "$*"; ssh "${opts[@]}" tyvi "sudo -n bash -c $q"; }
new() { ssh "${opts[@]}" vmi "$@"; }
cleanup() {
  rc=$?
  trap - EXIT
  if ((rc)); then
    if old "test -e '$stage/promoted'"; then
      new "python3 '$stage/activate.py' release '$stage'" || true
    else
      old "python3 '$stage/activate.py' recover '$stage'" || true
      new "python3 '$stage/activate.py' stop '$stage'" || true
    fi
  fi
  new "sed -i '/ vmi-activation-transfer\$/d' /root/.ssh/authorized_keys" || true
  old "find '$stage' -maxdepth 1 -name 'transfer*' -type f -delete" || true
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
python3 -B ../migrate.py selfcheck
python3 -B ../xui-domain/configure.py selfcheck
for side in old new; do
  "$side" "install -d -m 700 '$stage'; tee '$stage/activate.py' >/dev/null" < activate.py
  "$side" "tee '$stage/migrate.py' >/dev/null" < ../migrate.py
done
new "tee '$stage/xui-domain.py' >/dev/null" < ../xui-domain/configure.py
old "python3 '$stage/activate.py' prepare '$stage'"
ssh "${opts[@]}" tyvi "sudo -n cat '$stage/paths.json'" | new "tee '$stage/paths.json' >/dev/null"
ssh "${opts[@]}" tyvi "sudo -n cat '$stage/metadata.json'" | new "tee '$stage/metadata.json' >/dev/null"
new "python3 '$stage/activate.py' seed '$stage'"
old "test -e '$stage/transfer' || ssh-keygen -q -t ed25519 -N '' -C vmi-activation-transfer -f '$stage/transfer'"
pub=$(old "cat '$stage/transfer.pub'")
[[ "$pub" =~ ^ssh-ed25519\ [A-Za-z0-9+/=]+\ vmi-activation-transfer$ ]]
expiry=$(date -u -v+6H +%Y%m%d%H%M%SZ)
new "printf '%s\n' 'restrict,from=\"38.247.128.121\",expiry-time=\"$expiry\",command=\"/usr/bin/rrsync -wo $stage\" $pub' >> /root/.ssh/authorized_keys"
new 'cat /etc/ssh/ssh_host_ed25519_key.pub' | sed 's/^/77.216.157.56 /' | old "tee '$stage/known_hosts' >/dev/null"
old "python3 '$stage/activate.py' freeze '$stage'"
old "python3 '$stage/activate.py' transfer '$stage'"
new "python3 '$stage/activate.py' apply '$stage'"
new "python3 '$stage/activate.py' start '$stage'"
old "test -e '$stage/tunnel' || ssh-keygen -q -t ed25519 -N '' -C tyvi-vmi-service-tunnel -f '$stage/tunnel'"
pub=$(old "cat '$stage/tunnel.pub'")
[[ "$pub" =~ ^ssh-ed25519\ [A-Za-z0-9+/=]+\ tyvi-vmi-service-tunnel$ ]]
permissions=''
for p in 80 3010 8081 8082 8083 13210 18787 18788 19001 2096 15045 31982 31983; do
  permissions+=",permitopen=\"127.0.0.1:$p\""
done
new "sed -i '/ tyvi-vmi-service-tunnel\$/d' /root/.ssh/authorized_keys; printf '%s\n' 'restrict,port-forwarding,permitlisten=\"127.0.0.1:65535\"$permissions,from=\"38.247.128.121\",command=\"/bin/false\" $pub' >> /root/.ssh/authorized_keys"
old "python3 '$stage/activate.py' promote '$stage'"
new "python3 '$stage/activate.py' release '$stage'"
scp -q -o BatchMode=yes "vmi:$stage/activation.json" activation.json
printf 'Services now run on vmi; tyvi forwards existing entrypoints. DNS unchanged.\n'
