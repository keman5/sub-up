#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname "$0")"
mode=${BENCHMARK_MODE:-run}
if [[ ${BENCHMARK_MODE:-} == supplement ]]; then
  python3 -B supplement.py "${BENCHMARK_RESULT_DIR:?}"
  exit
fi
bench_stage=$(mktemp -d /tmp/vmi-benchmark.XXXXXX)
cleanup() { find "$bench_stage" -type f -delete; find "$bench_stage" -depth -type d -empty -delete; }
trap cleanup EXIT
# Match legacy WS clients; newer Xray rejects the existing non-TLS WS nodes.
if [[ $mode != vmi-stability ]]; then
curl -fLsS --retry 2 --max-time 120 https://github.com/XTLS/Xray-core/releases/download/v25.3.6/Xray-macos-arm64-v8a.zip -o "$bench_stage/xray.zip"
printf '%s  %s\n' 0d8486ab2eb089abcbc47a7c8d2004490c98dc8fd2ca760915ad746667aa7d7b "$bench_stage/xray.zip" | shasum -a 256 -c -
unzip -p "$bench_stage/xray.zip" xray > "$bench_stage/xray"
chmod 700 "$bench_stage/xray"
fi
curl -fLsS --retry 2 --max-time 120 https://github.com/XTLS/Xray-core/releases/download/v26.11.9/Xray-macos-arm64-v8a.zip -o "$bench_stage/xray-new.zip"
printf '%s  %s\n' 233f0c66681cd0726f81a6b2b6ed6a5710869e312047b522e46ed53035bebd26 "$bench_stage/xray-new.zip" | shasum -a 256 -c -
unzip -p "$bench_stage/xray-new.zip" xray > "$bench_stage/xray-new"
chmod 700 "$bench_stage/xray-new"
find "$bench_stage" -maxdepth 1 -type f -name '*.zip' -delete
python3 -B benchmark.py selfcheck
if [[ $mode == vmi-stability ]]; then
  python3 -B vmi_stability.py selfcheck
  python3 -B vmi_stability.py "$bench_stage"
  exit
fi
if [[ $mode == paired ]]; then
  python3 -B paired.py selfcheck
  python3 -B paired.py "$bench_stage"
  exit
fi
if [[ $mode == old-tyvi ]]; then
  python3 -B old_tyvi_remote.py selfcheck
  python3 -B old_tyvi.py "$bench_stage"
  exit
fi
if [[ $mode == sustained ]]; then
  python3 -B sustained.py selfcheck
  python3 -B sustained.py "$bench_stage"
  exit
fi
output=results.json
if [[ $mode == proxies ]]; then output=results-complete.json; fi
python3 -B benchmark.py "$mode" "$bench_stage" | tee "$output"
