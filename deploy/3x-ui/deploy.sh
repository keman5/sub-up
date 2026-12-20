#!/usr/bin/env bash
set -euo pipefail
root=$(cd "$(dirname "$0")" && pwd)
task=${XUI_TASK_DIR:-/tmp/3x-ui-update-20261130}
host=${XUI_SSH_HOST:-tyvi}
case $host in
  tyvi) caddyfile=/opt/tyvi-caddy/Caddyfile ;;
  51tokens) caddyfile=/opt/cf-origin-ssl/Caddyfile ;;
  *) echo 'Unsupported deployment host' >&2; exit 2 ;;
esac
[[ -s "$task/out/x-ui" && -s "$task/private/migrated.db" ]]
grep -q 'Tests .*2191 passed' "$task/frontend.log"
! grep -q '^FAIL' "$task/backend.log"
panel_sha=$(shasum -a 256 "$task/out/x-ui" | cut -d' ' -f1)
core_sha=$(shasum -a 256 "$task/out/xray-linux-amd64" | cut -d' ' -f1)
stage=$(ssh "$host" 'umask 077; mktemp -d /var/tmp/3x-ui-v312-deploy.XXXXXX')
[[ $stage == /var/tmp/3x-ui-v312-deploy.* ]]
scp -q "$task/out/x-ui.gz" "$task/out/xray-linux-amd64" "$root/apply-remote.sh" "$root/runtime-state.py" "$host:$stage/"
scp -q "$task/private/migrated.db" "$task/private/xray-config.json" "$host:$stage/"
scp -q "$task/private/original/before.json" "$host:$stage/original.json"
scp -q "$task/private/expected/before.json" "$host:$stage/expected.json"
ssh "$host" "gzip -dc '$stage/x-ui.gz' > '$stage/x-ui'; chmod 755 '$stage/x-ui'; sudo -n bash '$stage/apply-remote.sh' '$stage' '$panel_sha' '$core_sha' '$caddyfile'"
printf '%s\n' "$stage" > "$task/deployment-stage.txt"
