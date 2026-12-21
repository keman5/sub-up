#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"
HOST="${HOST:-tvi}"
UPIT_HOST="${UPIT_HOST:-51tokens}"
DRY_RUN=0
case "${1:-}" in
  --dry-run) DRY_RUN=1 ;;
  --help|-h) echo 'npm run deploy [-- --dry-run]'; exit 0 ;;
  '') ;;
  *) echo "Unknown option: $1" >&2; exit 2 ;;
esac
[[ $# -le 1 ]] || exit 2
TARGETS=(a1 3dbooks upit main)
HOSTS=("$HOST" "$HOST" "$UPIT_HOST" "$HOST")
DIRS=(/opt/sub2api-ap1-deploy /opt/sub2api-retired/sub2api-3dbooks-deploy-20260918151421 /opt/sub2api-deploy /opt/sub2api-deploy)
SERVICES=(sub2api sub2api-3dbooks sub2api sub2api)
PORTS=(8082 8083 8081 8081)
DATABASES=(sub2api_ap1 sub2api_3dbooks sub2api sub2api)
ORIGINS=(https://ap1.upit.top https://api.3dbooks.top https://sub2api.upit.top https://api.upit.top)
SITES=(https://a1.upit.top https://ai.3dbooks.top https://sub2api.upit.top https://ai.upit.top)
set_ssh() {
  SSH=(ssh -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=15 -o ServerAliveCountMax=3 "$1")
  if [[ "$1" == "$HOST" ]]; then SSH+=(sudo -n); fi
}
log() { printf '[deploy] %s\n' "$*"; }
if [[ "$DRY_RUN" == 1 ]]; then
  log 'Local frontend builds (main/3dbooks CPU panel off; a1 on), Go linux/amd64, Docker image; upload and docker load.'
  for i in "${!TARGETS[@]}"; do
    pages="sub2api-frontend-${TARGETS[$i]}"
    [[ "${TARGETS[$i]}" != upit ]] || pages=embedded
    log "${TARGETS[$i]}: ${HOSTS[$i]} ${DIRS[$i]} / ${SERVICES[$i]} / ${PORTS[$i]} / $pages / ${SITES[$i]}"
  done
  log 'Health-check each backend and Pages before continuing. Retired test is excluded.'
  exit 0
fi
for cmd in node npx go docker ssh gzip split curl python3; do
  command -v "$cmd" >/dev/null || { echo "Missing command: $cmd" >&2; exit 1; }
done
[[ -z "$(git status --porcelain=v1 --untracked-files=all)" ]] || { echo 'Deploy requires a clean checkout.' >&2; exit 1; }
[[ -z "$(git ls-files -u)" ]] || { echo 'Deploy requires all merge conflicts resolved.' >&2; exit 1; }
for marker in MERGE_HEAD REBASE_HEAD CHERRY_PICK_HEAD; do
  ! git rev-parse -q --verify "$marker" >/dev/null || { echo "Git operation in progress: $marker" >&2; exit 1; }
done
PNPM=(npx --yes pnpm@9.15.9)
# A remote Docker context would violate the local-build requirement.
endpoint="$(docker context inspect --format '{{.Endpoints.docker.Host}}')"
[[ "$endpoint" == unix://* && "${DOCKER_HOST:-$endpoint}" == unix://* ]] || { echo 'Use a local Docker unix socket context.' >&2; exit 1; }
docker info >/dev/null
[[ "$HOST" != "$UPIT_HOST" ]] || { echo 'The tvi and upit hosts must be distinct.' >&2; exit 1; }
python3 deploy/check-login-agreement.py
for host in "$HOST" "$UPIT_HOST"; do
  set_ssh "$host"
  "${SSH[@]}" bash -s <<'REMOTE'
set -euo pipefail
command -v python3 >/dev/null
docker compose version >/dev/null
docker image ls >/dev/null
REMOTE
done
"${PNPM[@]}" dlx wrangler whoami
work="$(mktemp -d "${TMPDIR:-/tmp}/sub2api-deploy.XXXXXX")"
trap 'rm -rf "$work"' EXIT
stamp="$(date +%Y%m%d%H%M%S)"
commit="$(git rev-parse --short HEAD)"
if [[ -n "${UPLOADED_RELEASE:-}" ]]; then
  [[ "$UPLOADED_RELEASE" =~ ^[0-9]{14}$ && -n "${PREBUILT_IMAGE:-}" ]] || { echo 'A resume requires a 14-digit release stamp and PREBUILT_IMAGE.' >&2; exit 2; }
  stamp="$UPLOADED_RELEASE"
  version_output="$(docker run --rm --network none --entrypoint /app/sub2api "$PREBUILT_IMAGE" -version 2>&1)"
  [[ "$version_output" == *"(commit: $commit,"* ]] || { echo 'Prebuilt image commit does not match the current checkout.' >&2; exit 1; }
  image="$PREBUILT_IMAGE"
else
  [[ -z "${PREBUILT_IMAGE:-}" ]] || { echo 'PREBUILT_IMAGE is only supported when resuming the same release.' >&2; exit 2; }
  image="sub2api:subapi-$commit-all-$stamp"
fi
log "Build and verify release $image"
bash deploy/build.sh "$work" "$image"
remote="/tmp/sub2api-deploy-$stamp"
docker save "$image" | gzip -c > "$work/image.tar.gz"
gzip -t "$work/image.tar.gz"
mkdir "$work/chunks"
split -b 1m "$work/image.tar.gz" "$work/chunks/chunk-"
for host in "$HOST" "$UPIT_HOST"; do
set_ssh "$host"
"${SSH[@]}" mkdir -p "$remote"
"${SSH[@]}" bash -s -- "$remote" <<'REMOTE'
set -euo pipefail
rm -f "$1"/chunk-* "$1/image.tar.gz"
REMOTE
for chunk in "$work"/chunks/chunk-*; do
  uploaded=0
  for attempt in 1 2 3 4 5; do
    if "${SSH[@]}" tee "$remote/$(basename "$chunk")" < "$chunk" >/dev/null; then uploaded=1; break; fi
    sleep "$attempt"
  done
  [[ "$uploaded" == 1 ]] || { echo 'Upload failed; no services changed.' >&2; exit 1; }
done
"${SSH[@]}" bash -s -- "$remote" "$image" <<'REMOTE'
set -euo pipefail
cat "$1"/chunk-* > "$1/image.tar.gz"
gzip -t "$1/image.tar.gz"
gzip -dc "$1/image.tar.gz" | docker load
docker image inspect "$2" >/dev/null
rm -rf "$1"
REMOTE
done
for i in "${!TARGETS[@]}"; do
  name="${TARGETS[$i]}"
  set_ssh "${HOSTS[$i]}"
  log "Deploy $name backend"
  "${SSH[@]}" bash -s -- "${DIRS[$i]}" "${SERVICES[$i]}" "$image" "${PORTS[$i]}" "$name" "$stamp" "${DATABASES[$i]}" <<'REMOTE'
set -euo pipefail
cd "$1"
service="$2"; image="$3"; port="$4"; name="$5"; stamp="$6"
# Compose override updates only the application, preserving secrets and shared dependencies.
override=docker-compose.override.yml
[[ ! -f "$override" || -f "$override.bak-$stamp" ]] || cp "$override" "$override.bak-$stamp"
docker compose config --format json | python3 -c 'import json,sys; c=json.load(sys.stdin); assert sys.argv[1] in c["services"]' "$service"
docker compose config --format json | python3 -c 'import json,sys; c=json.load(sys.stdin); assert not any(v.get("target") == "/app/sub2api" for v in c["services"][sys.argv[1]].get("volumes", [])), "Remove the obsolete /app/sub2api bind mount before deploying; it overrides the image binary"' "$service"
umask 077
backup="/opt/sub2api-release-backups/$stamp/$name"
mkdir -p "$backup"
[[ -f "$backup/docker-compose.yml" ]] || cp docker-compose.yml "$backup/"
[[ ! -f "$override" || -f "$backup/$override" ]] || cp "$override" "$backup/"
if [[ ! -f "$backup/database.dump" ]]; then
  docker exec sub2api-postgres sh -lc 'pg_dump -U "$POSTGRES_USER" -d "$1" --format=custom' sh "$7" > "$backup/database.dump.part"
  docker exec -i sub2api-postgres pg_restore --list < "$backup/database.dump.part" >/dev/null
  mv "$backup/database.dump.part" "$backup/database.dump"
fi
docker exec -i sub2api-postgres pg_restore --list < "$backup/database.dump" >/dev/null
echo "Verified release backup: $backup"
# Preserve existing override settings, including mounts and resource limits.
if [ -f "$override" ]; then
  docker compose -f "$override" config --no-consistency --format json > release-override.tmp.json
else
  printf '{}\n' > release-override.tmp.json
fi
python3 - "$service" "$image" "$override" <<'PY'
import json,sys
with open('release-override.tmp.json') as f:
    config=json.load(f)
config.pop('name', None)
config.setdefault('services', {}).setdefault(sys.argv[1], {}).update(image=sys.argv[2], restart='unless-stopped')
with open(sys.argv[3], 'w') as f:
    json.dump(config, f)
PY
rm release-override.tmp.json
docker compose -f docker-compose.yml -f "$override" up -d --no-deps --pull never "$service"
container="$(docker compose -f docker-compose.yml -f "$override" ps -q "$service")"
[[ "$(docker inspect -f '{{.Config.Image}}' "$container")" == "$image" ]]
healthy=0
for attempt in $(seq 1 60); do
  if [[ "$(docker inspect -f '{{.State.Health.Status}}' "$container")" == healthy ]]; then healthy=1; break; fi
  sleep 2
done
[[ "$healthy" == 1 ]]
curl -fsS --max-time 15 "http://127.0.0.1:$port/health" | python3 -c 'import json,sys; assert json.load(sys.stdin)["status"] == "ok"'
REMOTE
  curl -fsS --retry 3 --max-time 20 "${ORIGINS[$i]}/health" | python3 -c 'import json,sys; assert json.load(sys.stdin)["status"] == "ok"'
  python3 deploy/check-login-agreement.py "$name"
  if [[ "$name" == upit ]]; then
    continue
  fi
  log "Publish $name Pages"
  node scripts/inject-pages-public-settings.mjs --settings-url "${ORIGINS[$i]}/api/v1/settings/public" --html "$work/$name/index.html"
  "${PNPM[@]}" dlx wrangler pages deploy "$work/$name" --project-name "sub2api-frontend-$name" --branch subapi
  curl -fsS --retry 5 --retry-delay 3 --max-time 20 "${SITES[$i]}/health" | python3 -c 'import json,sys; assert json.load(sys.stdin)["status"] == "ok"'
done
HOST="$HOST" DEPLOY_SUDO=1 bash deploy/a1-sync-release.sh --apply
python3 deploy/check-login-agreement.py
log "All four environments and subscription sync consumer deployed: $image"
