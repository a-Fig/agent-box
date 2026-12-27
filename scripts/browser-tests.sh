#!/usr/bin/env bash
# The dashboard's browser tests, each file against its own devserver, all at once. CI runs it, and it
# runs on a box, medium or larger. Set CHROMIUM_PATH to a Chromium or Chrome; without it, one is downloaded.
set -euo pipefail
cd "$(dirname "$0")/.."

tmp=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null || true; rm -rf "$tmp"' EXIT
npm install --prefix "$tmp" --silent playwright-core@1.66.1
if [ -z "${CHROMIUM_PATH:-}" ]; then
  "$tmp/node_modules/.bin/playwright-core" install chromium-headless-shell
fi
export NODE_PATH=$tmp/node_modules
go build -o "$tmp/devserver" ./internal/dash/devserver

# serve <port> <scenario>: a devserver, once it answers.
serve() {
  "$tmp/devserver" -addr "127.0.0.1:$1" -scenario "$2" -still >"$tmp/$1.log" 2>&1 &
  curl -sS -o "$tmp/$1.state" --retry 20 --retry-delay 1 --retry-connrefused "http://127.0.0.1:$1/api/state" ||
    { cat "$tmp/$1.log"; return 1; }
}

port=7800
tests=()
for file in internal/dash/devserver/*.test.mjs; do
  name=$(basename "$file" .test.mjs)
  case $name in
    jobs | notes) scenario=busy ;;
    history) scenario=week ;;
    asks) scenario=asking ;;
    controller | order | overview) scenario=controller ;;
    *) scenario=headless ;;
  esac
  serve $port $scenario
  export DASH_FIXTURE_URL=http://127.0.0.1:$port
  if [ "$name" = order ]; then # it also reads a PC's own dashboard
    port=$((port + 1))
    serve $port cloud
    export DASH_HOST_URL=http://127.0.0.1:$port
  fi
  node --test "$file" >"$tmp/$name.out" 2>&1 &
  tests+=("$name:$!")
  port=$((port + 1))
done

failed=0
for t in "${tests[@]}"; do
  if wait "${t#*:}"; then
    echo "ok   ${t%:*}"
  else
    echo "FAIL ${t%:*}"
    cat "$tmp/${t%:*}.out"
    failed=1
  fi
done
exit $failed
