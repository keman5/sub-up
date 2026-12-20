#!/usr/bin/env bash
set -euo pipefail

ssh -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=15 tyvi 'sudo -n bash -se' <<'REMOTE'
set -euo pipefail
exec 9>/run/lock/warp-docker-proxy-deploy.lock
flock -n 9
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
export DEBIAN_FRONTEND=noninteractive
containers=(sub2api sub2api-ap1 sub2api-3dbooks)

ip -4 -brief addr show docker0 | grep -Fq '172.17.0.1/16'
if ! dpkg-query -W -f='${db:Status-Status}\n' cloudflare-warp 2>/dev/null | grep -Fxq installed; then
  curl -fsSL --retry 2 --max-time 20 https://pkg.cloudflareclient.com/pubkey.gpg -o "$work/warp.asc"
  printf '%s  %s\n' 0f37fc298c98e88ee3c0ee68c95b69f1dba9eb477abe3167e13982105911264d "$work/warp.asc" | sha256sum -c -
  gpg --batch --dearmor --output "$work/warp.gpg" "$work/warp.asc"
  install -m 644 "$work/warp.gpg" /usr/share/keyrings/cloudflare-warp-archive-keyring.gpg
  source_file=/etc/apt/sources.list.d/cloudflare-client.list
  printf '%s\n' 'deb [arch=amd64 signed-by=/usr/share/keyrings/cloudflare-warp-archive-keyring.gpg] https://pkg.cloudflareclient.com/ jammy main' > "$work/warp.list"
  if test -e "$source_file"; then
    cmp "$work/warp.list" "$source_file"
  else
    install -m 644 "$work/warp.list" "$source_file"
  fi
  apt-get -o "Dir::Etc::sourcelist=$source_file" -o 'Dir::Etc::sourceparts=-' -o 'APT::Get::List-Cleanup=false' update
fi
apt-get install -y --no-install-recommends cloudflare-warp socat
systemctl enable --now warp-svc.service
warp=(warp-cli --accept-tos)
for attempt in {1..12}; do
  if "${warp[@]}" status >/dev/null 2>&1; then break; fi
  sleep 1
done
if ! "${warp[@]}" registration show >/dev/null 2>&1; then
  "${warp[@]}" registration new
fi
"${warp[@]}" mode proxy
"${warp[@]}" proxy port 40000
"${warp[@]}" connect

for attempt in {1..15}; do
  if curl -fsS --noproxy '' --socks5-hostname 127.0.0.1:40000 --max-time 4 +    https://www.cloudflare.com/cdn-cgi/trace 2>/dev/null | tr -d '\r' | grep -Eq '^warp=(on|plus)$'; then
    break
  fi
  test "$attempt" != 15
  sleep 2
done

for container in "${containers[@]}"; do
  pid=$(docker inspect -f '{{.State.Pid}}' "$container")
  source=$(nsenter -t "$pid" -n ip -4 route get 172.17.0.1 | awk '{for(i=1;i<NF;i++) if($i=="src") print $(i+1)}')
  bridge=$(ip -4 route get "$source" | awk '{for(i=1;i<NF;i++) if($i=="dev") print $(i+1)}')
  [[ $bridge =~ ^br-[0-9a-f]{12}$ ]]
  subnet=$(ip -4 route show dev "$bridge" scope link | awk '$1 ~ /\// {print $1}')
  [[ $subnet =~ ^172\.[0-9]+\.[0-9]+\.[0-9]+/[0-9]+$ ]]
  ufw allow in on "$bridge" from "$subnet" to 172.17.0.1 port 40001 proto tcp comment 'Sub2API WARP SOCKS'
done

cat > "$work/warp-docker-proxy.service" <<'UNIT'
[Unit]
Description=Expose Cloudflare WARP SOCKS proxy to Sub2API Docker bridges
After=network-online.target warp-svc.service docker.service
Wants=network-online.target warp-svc.service docker.service

[Service]
DynamicUser=yes
NoNewPrivileges=yes
ExecStart=/usr/bin/socat TCP4-LISTEN:40001,bind=172.17.0.1,fork,reuseaddr TCP4:127.0.0.1:40000
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
UNIT
systemd-analyze verify "$work/warp-docker-proxy.service"
install -m 644 "$work/warp-docker-proxy.service" /etc/systemd/system/warp-docker-proxy.service
systemctl daemon-reload
systemctl enable --now warp-docker-proxy.service

for container in "${containers[@]}"; do
  pid=$(docker inspect -f '{{.State.Pid}}' "$container")
  nsenter -t "$pid" -n curl -fsS --noproxy '' --socks5-hostname 172.17.0.1:40001 \
    --retry 3 --retry-all-errors --max-time 8 https://www.cloudflare.com/cdn-cgi/trace |
    tr -d '\r' | grep -Eq '^warp=(on|plus)$'
  printf '%s: WARP egress verified\n' "$container"
done
REMOTE
