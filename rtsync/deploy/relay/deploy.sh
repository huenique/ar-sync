#!/usr/bin/env bash
# Build arsync-relay and (re)start it on the droplet (ssh alias `silong`).
# Run from rtsync/deploy/relay in Git Bash. It does not touch nginx; see
# README.md for the one-time nginx step.
set -euo pipefail
cd "$(dirname "$0")"
ver=$(git rev-parse --short HEAD)
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o arsync-relay ../../cmd/arsync-relay
ssh silong 'mkdir -p /opt/rtsync-relay /etc/rtsync-relay /var/lib/rtsync-relay/data &&
  chown 65532:65532 /var/lib/rtsync-relay/data && chmod 700 /var/lib/rtsync-relay/data &&
  [ -f /etc/rtsync-relay/stores.json ] || echo "{\"stores\":{}}" > /etc/rtsync-relay/stores.json;
  chown root:65532 /etc/rtsync-relay/stores.json && chmod 640 /etc/rtsync-relay/stores.json'
scp -q Dockerfile arsync-relay silong:/opt/rtsync-relay/
rm -f arsync-relay
ssh silong "cd /opt/rtsync-relay && docker build -q -t rtsync-relay:$ver . &&
  (docker rm -f rtsync-relay >/dev/null 2>&1 || true) &&
  docker run -d --name rtsync-relay --restart unless-stopped \
    -p 127.0.0.1:47900:47900 \
    -v /var/lib/rtsync-relay/data:/data -v /etc/rtsync-relay:/config:ro \
    --read-only --cap-drop ALL --security-opt no-new-privileges \
    --memory 256m --pids-limit 64 \
    --log-opt max-size=10m --log-opt max-file=3 \
    rtsync-relay:$ver && sleep 1 && curl -fsS http://127.0.0.1:47900/v1/health"
