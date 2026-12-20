#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname "$0")"
local_stage=$(mktemp -d)
trap 'rm -rf -- "$local_stage"' EXIT
if [[ -n ${LOBE_GATEWAY_SOURCE:-} ]]; then
  cp -- "$LOBE_GATEWAY_SOURCE" "$local_stage/source.tar.gz"
else
  curl -fsSL --retry 2 --retry-all-errors --max-time 60 \
    https://codeload.github.com/lobehub/lobehub-gateway/tar.gz/refs/tags/0.5.0 -o "$local_stage/source.tar.gz"
fi
printf '%s  %s\n' 79dfe4201f65eb95e5620b167c6da54124589ce3ea97fd134e15d659584ba508 "$local_stage/source.tar.gz" | shasum -a 256 -c -
tar -xzf "$local_stage/source.tar.gz" -C "$local_stage"
(
  cd "$local_stage/lobehub-gateway-0.5.0"
  python3 - <<'PY'
from pathlib import Path

for component in ('agent', 'device'):
    path = Path(f'{component}-gateway-go/internal/gateway/auth.go')
    source = path.read_text()
    start = source.index('\tif msg.TokenType == "apiKey" {')
    end = source.index('\n\tif msg.Token == a.cfg.ServiceToken {', start)
    source = source[:start] + '''\tif msg.TokenType == "apiKey" {
        // A self-hosted gateway only accepts API keys from its own deployment.
        baseURL := os.Getenv("LOBE_API_BASE_URL")
        if baseURL == "" {
            return "", errors.New("LOBE_API_BASE_URL is required for API key authentication")
        }
        return verifyAPIKey(ctx, baseURL, msg.Token)
    }
''' + source[end:]
    assert source.count('http.DefaultClient.Do(req)') == 1
    source = source.replace('http.DefaultClient.Do(req)', '''(&http.Client{
        Timeout: 10 * time.Second,
        CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
    }).Do(req)''')
    source = source.replace('"net/url"', '"net/url"\n\t"os"')
    path.write_text(source)

test = Path('agent-gateway-go/internal/gateway/v2_test.go')
source = test.read_text()
assert source.count('defer identity.Close()') == 1
assert source.count('"serverUrl": identity.URL,') == 1
source = source.replace('defer identity.Close()', 'defer identity.Close()\n\tt.Setenv("LOBE_API_BASE_URL", identity.URL)')
test.write_text(source.replace('"serverUrl": identity.URL,', '"serverUrl": "https://unused.invalid",'))
PY
  export GOCACHE="$local_stage/go-cache"
  mkdir "$GOCACHE"
  go clean -cache
  gofmt -w {agent,device}-gateway-go/internal/gateway/auth.go agent-gateway-go/internal/gateway/v2_test.go
  go test ./...
  (cd agent-gateway-go && go test ./...)
  (cd device-gateway-go && go test ./...)
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$local_stage/gateway" ./cmd/gateway
)
digest=$(shasum -a 256 "$local_stage/gateway" | awk '{print $1}')
ssh_options=(-o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=15)
ssh "${ssh_options[@]}" 51tokens 'install -d -m 700 /opt/lobehub'
scp "${ssh_options[@]}" compose.yaml Caddyfile.public 51tokens:/opt/lobehub/
scp "${ssh_options[@]}" "$local_stage/gateway" "51tokens:/opt/lobehub/.gateway-$digest"
ssh "${ssh_options[@]}" 51tokens "bash -se -- $digest" <<'REMOTE'
set -euo pipefail
umask 077
cd /opt/lobehub
exec 9>/run/lock/lobehub-deploy.lock
flock -n 9
gateway_binary=/opt/lobehub/gateway-$1
printf '%s  %s\n' "$1" ".gateway-$1" | sha256sum -c -
chmod 755 ".gateway-$1"
mv -T ".gateway-$1" "$gateway_binary"

if [[ ! -e .env ]]; then
  stage=$(mktemp)
  trap 'rm -f -- "$stage"' EXIT
  {
    printf 'KEY_VAULTS_SECRET=%s\n' "$(openssl rand -base64 32)"
    printf 'AUTH_SECRET=%s\n' "$(openssl rand -base64 32)"
    printf 'POSTGRES_PASSWORD=%s\n' "$(openssl rand -hex 24)"
    printf 'RUSTFS_ACCESS_KEY=%s\n' "$(openssl rand -hex 12)"
    printf 'RUSTFS_SECRET_KEY=%s\n' "$(openssl rand -hex 24)"
    printf 'GATEWAY_SERVICE_TOKEN=%s\n' "$(openssl rand -hex 32)"
    node <<'NODE'
const {generateKeyPairSync,randomBytes} = require('node:crypto');
const {privateKey,publicKey} = generateKeyPairSync('rsa', {modulusLength:2048});
const meta = {alg:'RS256', kid:randomBytes(8).toString('hex'), use:'sig'};
for (const [name,key] of [['JWKS_KEY',privateKey],['JWKS_PUBLIC_KEY',publicKey]]) {
  console.log(name + '=' + JSON.stringify({keys:[{...key.export({format:'jwk'}), ...meta}]}));
}
NODE
  } > "$stage"
  install -m 600 "$stage" .env
fi

origin=https://lobe.upit.top
env_stage=$(mktemp --tmpdir=/opt/lobehub .env.next.XXXXXX)
trap 'rm -f -- "$env_stage"' EXIT
awk '!/^(APP_URL|S3_ENDPOINT|AGENT_GATEWAY_URL|DEVICE_GATEWAY_PUBLIC_URL|LOBE_GATEWAY_BINARY)=/' .env > "$env_stage"
printf 'APP_URL=%s\nS3_ENDPOINT=%s\nAGENT_GATEWAY_URL=%s\nDEVICE_GATEWAY_PUBLIC_URL=%s/device-gateway\nLOBE_GATEWAY_BINARY=%s\n' \
  "$origin" "$origin" "$origin" "$origin" "$gateway_binary" >> "$env_stage"
docker compose --env-file "$env_stage" config --quiet
if ! cmp -s .env "$env_stage"; then
  cp -p --no-clobber .env .env.before-public
  mv -T "$env_stage" .env
fi
docker compose config --quiet
docker compose --parallel 2 pull --quiet
docker compose up -d --no-build --wait --wait-timeout 180
curl --noproxy '*' -fsS --retry 18 --retry-all-errors --retry-delay 3 --max-time 5 -o /dev/null http://127.0.0.1:13210/signin
curl --noproxy '*' -fsS --max-time 5 -o /dev/null http://127.0.0.1:19000/health
curl --noproxy '*' -fsS --max-time 5 -o /dev/null http://127.0.0.1:18787/health
curl --noproxy '*' -fsS --max-time 5 -o /dev/null http://127.0.0.1:18788/health

edge=/opt/cf-origin-ssl
main="$edge/Caddyfile"
exec 8>/run/lock/luke-domains.lock
flock -w 15 8
if ! grep -Fxq 'import lobehub.caddy' "$main"; then
  ! grep -Eq '^(https?://)?lobe\.upit\.top([ :{,]|$)' "$main"
  candidate=$(mktemp "$edge/.lobehub.XXXXXX")
  trap 'rm -f -- "$env_stage" "$candidate"' EXIT
  install -m 644 Caddyfile.public "$edge/lobehub.caddy"
  original_hash=$(sha256sum "$main")
  cp -p "$main" "$candidate"
  printf '\nimport lobehub.caddy\n' >> "$candidate"
  docker exec cf-origin-ssl caddy validate --config "/etc/caddy/${candidate##*/}" --adapter caddyfile
  test "$original_hash" = "$(sha256sum "$main")"
  backup=$(mktemp "$edge/backups/Caddyfile.lobehub.XXXXXX")
  cp -p "$main" "$backup"
  mv -T "$candidate" "$main"
  if ! docker exec cf-origin-ssl caddy reload --config /etc/caddy/Caddyfile --adapter caddyfile; then
    cp -p "$backup" "$candidate"
    mv -T "$candidate" "$main"
    exit 1
  fi
elif ! cmp -s Caddyfile.public "$edge/lobehub.caddy"; then
  backup=$(mktemp "$edge/backups/lobehub.caddy.XXXXXX")
  cp -p "$edge/lobehub.caddy" "$backup"
  candidate=$(mktemp "$edge/.lobehub.XXXXXX")
  trap 'rm -f -- "$env_stage" "$candidate"' EXIT
  install -m 644 Caddyfile.public "$candidate"
  mv -T "$candidate" "$edge/lobehub.caddy"
  if ! docker exec cf-origin-ssl caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile ||
     ! docker exec cf-origin-ssl caddy reload --config /etc/caddy/Caddyfile --adapter caddyfile; then
    cp -p "$backup" "$candidate"
    mv -T "$candidate" "$edge/lobehub.caddy"
    exit 1
  fi
fi
docker compose ps -a
REMOTE
