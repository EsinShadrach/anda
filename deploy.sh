#!/usr/bin/env bash
# Build locally, sync to the VM and (re)start Anda. Usage: ./deploy.sh
# Artifacts are built here, not on the VM: compiling Go and Next.js needs more memory and CPU
# than the small VM can spare while it's serving films.
set -euo pipefail
cd "$(dirname "$0")"
HOST="${HOST:-ubuntu@102.211.122.192}"
VM="${VM-anda-1}"   # its name in Pantech, to open SSH; set VM= (empty) for a box with SSH already open
KEY="${KEY:-$HOME/.ssh/anda_ed25519}"
IP="${HOST#*@}"
DOMAIN="${DOMAIN:-anda.${IP//./-}.sslip.io}"
SSH="ssh -i $KEY $HOST"

echo "==> go build (linux/amd64)"
(cd server && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/anda ./cmd/anda)

echo "==> next build"
(cd web && { [ -d node_modules ] || npm ci; } && npm run build -- --webpack)

# The API serves the web app too (no separate web container): stage the export beside it.
rm -rf server/bin/web && cp -R web/out server/bin/web

# Port 22 is closed by default. The pantech CLI (signed in to the rsty-marlin org) opens it to
# this machine's address for 15 minutes; the session it starts ends at once (no input).
if [ -n "$VM" ]; then
  echo "==> open SSH to $VM for 15 minutes"
  pantech vm ssh "$VM" -- -i "$KEY" -o IdentitiesOnly=yes -T </dev/null >/dev/null
fi

echo "==> sync"
rsync -az --delete -e "ssh -i $KEY" \
  --exclude .git --exclude .claude --exclude node_modules --exclude .next --exclude .env --exclude '*.db*' \
  ./ "$HOST:~/anda/"

# LiveKit's API key and secret are generated on the VM once, never synced or committed. The
# address lines are rewritten every time, so an .env brought from another VM ends up right.
$SSH "cd ~/anda && touch .env && chmod 600 .env && \
  { grep -q '^LIVEKIT_SECRET=' .env || printf 'LIVEKIT_KEY=API%s\nLIVEKIT_SECRET=%s\n' \"\$(openssl rand -hex 6)\" \"\$(openssl rand -hex 32)\" >> .env; } && \
  sed -i '/^LIVEKIT_NODE_IP=/d; /^ANDA_DOMAIN=/d' .env && \
  printf 'LIVEKIT_NODE_IP=%s\nANDA_DOMAIN=%s\n' '$IP' '$DOMAIN' >> .env"

$SSH 'cd ~/anda && docker compose up -d --build --remove-orphans && \
  { docker compose exec -T caddy caddy reload --config /etc/caddy/Caddyfile || docker compose restart caddy; } && \
  docker compose ps'

echo "Anda: https://$DOMAIN"
