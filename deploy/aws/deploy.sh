#!/usr/bin/env bash
# Ship the stack to the AWS server (ADR-095): build each service for ARM here, copy the images
# and the compose files over SSH, write the server's env file from the settings and secrets,
# and restart what changed. No registry, nothing built on the server.
#
#   deploy/aws/deploy.sh            build, ship and restart
#   deploy/aws/deploy.sh --env-only refresh settings and secrets, restart
#   AG_NO_TUNNEL=1 deploy/aws/deploy.sh   run without the Cloudflare tunnel (nothing public yet)
#
# Needs: the server from `make aws-up` (its address from Terraform), credentials/aws/agentgrid-deploy.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
cd "$ROOT"
grep -q '^[A-Z_]*=.*example\.com' deploy/aws/prod.env && { echo "deploy: put your own domain in deploy/aws/prod.env first" >&2; exit 1; }
KEY=credentials/aws/agentgrid-deploy
TF="$HOME/.local/bin/terraform"
command -v terraform >/dev/null && TF=terraform
HOST=${AG_HOST:-$("$TF" -chdir=deploy/aws/terraform output -raw server_ip)}
TAG=${AG_TAG:-$(git rev-parse --short HEAD)}
[ "${1:-}" = "--env-only" ] && TAG=${AG_TAG:-latest} # settings only: keep the images the server already has
SSH=(ssh -i "$KEY" -o StrictHostKeyChecking=accept-new -o ConnectTimeout=15 "ubuntu@$HOST")
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

# The services that run in production, as image name and Go module.
SERVICES=("switchd switch" "backofficed backoffice" "bankd bank" "pspd psp")

# 1. The server's env file: the non-secret production settings, then the secrets.
{
  echo "# Written by deploy/aws/deploy.sh on $(date -u +%FT%TZ). Do not edit on the server."
  echo "AG_TAG=$TAG"
  cat deploy/aws/prod.env
  # The secrets this stack reads. Values that differ in production go in credentials/prod.env.
  for k in AUTH_KEY GOOGLE_CLIENT_ID GOOGLE_CLIENT_SECRET MAIL MAIL_FROM SMTP_HOST SMTP_PORT SMTP_USER SMTP_PASSWORD \
           ASSISTANT_MODEL LLM_API_KEY LLM_BASE_URL LLM_MODEL TWILIO_ACCOUNT_SID TWILIO_AUTH_TOKEN TWILIO_WHATSAPP_FROM \
           WHATSAPP_ADDR WHATSAPP_SHOPS GATEWAY_NOTIFIER DATABASE_URL ADMIN_TOKEN CLOUDFLARE_TUNNEL_TOKEN AGENT_RECORD_KEY; do
    v=$(grep -h "^$k=" credentials/.env credentials/prod.env 2>/dev/null | tail -1 | cut -d= -f2- || true)
    if [ -n "$v" ]; then echo "$k=$v"; fi
  done
} > "$WORK/agentgrid.env"
RUN="switch backoffice psp-alpha bank-a bank-b postgres redpanda cloudflared"
if [ "${AG_NO_TUNNEL:-}" = 1 ]; then
  grep -q '^CLOUDFLARE_TUNNEL_TOKEN=' "$WORK/agentgrid.env" || echo "CLOUDFLARE_TUNNEL_TOKEN=none" >> "$WORK/agentgrid.env"
  RUN=${RUN% cloudflared}
fi
for k in DATABASE_URL ADMIN_TOKEN CLOUDFLARE_TUNNEL_TOKEN AUTH_KEY; do
  grep -q "^$k=." "$WORK/agentgrid.env" || { echo "deploy: $k is not set in credentials/.env or credentials/prod.env" >&2; exit 1; }
done
chmod 600 "$WORK/agentgrid.env"

# 2. Images, unless only settings changed.
if [ "${1:-}" != "--env-only" ]; then
  for s in "${SERVICES[@]}"; do
    set -- $s
    echo "building $1 for arm64 ..."
    docker buildx build --quiet --platform linux/arm64 -f platform/Dockerfile --build-arg MODULE="$2" --build-arg CMD="$1" \
      -t "agentgrid/$1:$TAG" --output "type=docker,dest=$WORK/$1.tar" . >/dev/null
  done
  echo "copying images to $HOST ..."
  for s in "${SERVICES[@]}"; do
    set -- $s
    gzip -c "$WORK/$1.tar" | "${SSH[@]}" "gunzip | docker load -q"
    "${SSH[@]}" "docker tag agentgrid/$1:$TAG agentgrid/$1:latest"
  done
fi

# 3. Compose files, the demo configuration they mount, and the env file.
"${SSH[@]}" "mkdir -p /opt/agentgrid/platform/compose /opt/agentgrid/platform/config"
scp -q -i "$KEY" platform/compose/docker-compose.yml platform/compose/docker-compose.prod.yml "ubuntu@$HOST:/opt/agentgrid/platform/compose/"
scp -q -i "$KEY" -r platform/config/. "ubuntu@$HOST:/opt/agentgrid/platform/config/"
scp -q -i "$KEY" "$WORK/agentgrid.env" "ubuntu@$HOST:/opt/agentgrid/agentgrid.env"

# 4. Start or update. Only the services that changed are recreated.
"${SSH[@]}" "cd /opt/agentgrid/platform/compose && chmod 600 /opt/agentgrid/agentgrid.env && \
  docker compose -p agentgrid -f docker-compose.yml -f docker-compose.prod.yml --env-file /opt/agentgrid/agentgrid.env \
    up -d --no-build --remove-orphans $RUN && \
  docker image prune -f >/dev/null && docker compose -p agentgrid ps --format '{{.Service}}\t{{.Status}}'"
echo "deployed $TAG to $HOST"
