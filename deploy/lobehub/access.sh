#!/usr/bin/env bash
set -euo pipefail

state="$HOME/.ssh/lobehub"
install -d -m 700 "$state"
socket="$state/control"
if ! ssh -S "$socket" -O check 51tokens >/dev/null 2>&1; then
  ssh -fNM -S "$socket" -o BatchMode=yes -o ExitOnForwardFailure=yes \
    -o ConnectTimeout=15 -o ServerAliveInterval=30 -o ServerAliveCountMax=3 \
    -L 127.0.0.1:13210:127.0.0.1:13210 \
    -L 127.0.0.1:19000:127.0.0.1:19000 \
    -L 127.0.0.1:18787:127.0.0.1:18787 51tokens
fi
printf '%s\n' 'http://localhost:13210'
