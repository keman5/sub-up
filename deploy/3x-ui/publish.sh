#!/usr/bin/env bash
set -euo pipefail
root=$(cd "$(dirname "$0")" && pwd)
task=${XUI_TASK_DIR:-/tmp/3x-ui-update-20261130}
host=${XUI_SSH_HOST:-tyvi}
[[ $host == tyvi || $host == 51tokens ]]
record="$task/record"
stage=$(cat "$task/deployment-stage.txt")
[[ $stage == /var/tmp/3x-ui-v312-deploy.* ]]
grep -q '"success": true' "$task/live-verification.json"
grep -q '"success":true' "$task/public-verification.json"
mkdir -p "$record"
cp "$root/"*.sh "$root/"*.py "$root/"*.md "$root/"*.mjs "$record/"
cp "$task/upstream-source.tar.gz" "$task/frontend.log" "$task/backend.log" "$task/preflight.log" "$task/deploy.log" "$task/live-verification.json" "$record/"
if [[ -f "$task/first-attempt.log" ]]; then cp "$task/first-attempt.log" "$record/"; fi
cp "$task/public-verification.json" "$record/"
git -C "$task/source" add -N .
git -C "$task/source" diff --binary > "$record/customizations.patch"
source_dir=$(cd "$task/source" && pwd -P)
COPYFILE_DISABLE=1 tar -czf "$record/customized-source.tar.gz" \
  --exclude=source/.git --exclude=source/frontend/node_modules \
  --exclude=source/internal/web/dist --exclude='*/__pycache__' -C "$(dirname "$source_dir")" source
ssh "$host" "sudo -n cat '$stage/backup-path.txt'" > "$task/backup-path.txt"
python3 - "$task" "$host" <<'PY'
import datetime, hashlib, json, sys
from pathlib import Path
p=Path(sys.argv[1])
manifest={
    'deployment_host':sys.argv[2],
    'upstream_repository':'https://github.com/MHSanaei/3x-ui',
    'upstream_tag':'v3.12.0',
    'upstream_commit':'0ed4e0355cf1fe94a396d60cb637745a2ded28ec',
    'panel_version':'3.12.0',
    'xray_version':'26.11.9',
    'built_locally':True,
    'target':'linux/amd64, static CGO/musl',
    'recorded_at':datetime.datetime.now(datetime.timezone.utc).isoformat(),
    'customizations':['sponsors_disabled','yaml_download_and_qr','version_comparison'],
    'loading_fix':'included in upstream 3.12.0',
    'version_policy':'official version only; no custom or timestamp suffix',
    'historical_records_copied':{'files':96,'tree_sha256':'c5b54e3dc00609acbd26b4338ab437ca054959756a7af0bed686d9cab6df79a7'},
    'backup_path':(p/'backup-path.txt').read_text().strip(),
    'frontend_tests':2191,
    'frontend_test_files':229,
    'backend_tests':'full suite passed',
    'live_verification':json.loads((p/'live-verification.json').read_text()),
    'public_verification':json.loads((p/'public-verification.json').read_text()),
    'executable_sha256':hashlib.sha256((p/'out/x-ui').read_bytes()).hexdigest(),
    'xray_sha256':hashlib.sha256((p/'out/xray-linux-amd64').read_bytes()).hexdigest(),
}
if sys.argv[2] == '51tokens':
    manifest.pop('historical_records_copied')
    manifest['historical_records_preserved'] = True
(p/'record/manifest.json').write_text(json.dumps(manifest,indent=2)+'\n')
PY
(cd "$record"; find . -maxdepth 1 -type f ! -name SHA256SUMS -exec shasum -a 256 {} + > SHA256SUMS)
COPYFILE_DISABLE=1 tar -czf "$task/release-record.tar.gz" -C "$record" .
scp -q "$task/release-record.tar.gz" "$host:$stage/"
ssh "$host" "sudo -n bash -se -- '$stage'" <<'REMOTE'
stage=$1
record=/opt/3x-ui-customizations/releases/20261130-v3.12.0
umask 077
mkdir -p "$record"
tar --no-same-owner -xzf "$stage/release-record.tar.gz" -C "$record"
cd "$record"
sha256sum --quiet -c SHA256SUMS
[[ $(/usr/local/x-ui/x-ui -v) == 3.12.0 ]]
ln -s releases/20261130-v3.12.0 /opt/3x-ui-customizations/current.next
mv -Tf /opt/3x-ui-customizations/current.next /opt/3x-ui-customizations/current
printf 'Recorded current release: %s\n' "$record"
REMOTE
