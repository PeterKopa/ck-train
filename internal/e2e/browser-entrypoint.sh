#!/bin/sh
set -eu

# Keep the CDP proxy on IPv4 loopback only.
socat TCP4-LISTEN:9222,fork,bind=127.0.0.1 TCP4:127.0.0.1:9223 &

exec /headless-shell/headless-shell --no-sandbox --use-gl=angle --use-angle=swiftshader --remote-debugging-port=9223 "$@"
