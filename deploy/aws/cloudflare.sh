#!/usr/bin/env bash
# Set up Cloudflare for the AWS server (ADR-095), idempotently, with CLOUDFLARE_API_TOKEN from
# credentials/.env (permissions: Zone DNS Edit, Account Cloudflare Tunnel Edit, Account Access
# Apps and Policies Edit):
#   - a tunnel "agentgrid" whose routes send app.<domain> to the payment app, ops.<domain> to the
#     back office and wa.<domain> to the WhatsApp webhook port;
#   - proxied DNS records for those names, pointing at the tunnel;
#   - a Cloudflare Access login in front of ops.<domain>, letting in only OPS_EMAILS;
#   - the tunnel's token written to credentials/prod.env as CLOUDFLARE_TUNNEL_TOKEN.
# Re-running it changes nothing that is already right.
set -euo pipefail
cd "$(dirname "$0")/../.."
set -a; . ./credentials/.env; [ -f credentials/prod.env ] && . ./credentials/prod.env; set +a

DOMAIN=${AG_DOMAIN:?set AG_DOMAIN in credentials/.env: your domain, such as example.com}
: "${CLOUDFLARE_API_TOKEN:?set CLOUDFLARE_API_TOKEN in credentials/.env}"
: "${OPS_EMAILS:?set OPS_EMAILS (comma separated) in credentials/.env: who may open ops.$DOMAIN}"
API=https://api.cloudflare.com/client/v4
cf() { # cf METHOD PATH [JSON]
  local out
  out=$(curl -sS -X "$1" "$API$2" -H "Authorization: Bearer $CLOUDFLARE_API_TOKEN" -H "Content-Type: application/json" ${3:+--data "$3"})
  python3 -c 'import sys,json; d=json.loads(sys.argv[1]);
if not d.get("success", False): sys.exit("cloudflare: " + json.dumps(d.get("errors")))
print(json.dumps(d["result"]))' "$out"
}
jq_() { python3 -c "import sys,json; d=json.load(sys.stdin); print($1)"; }

ZONE=$(cf GET "/zones?name=$DOMAIN")
ZONE_ID=$(echo "$ZONE" | jq_ 'd[0]["id"]')
ACCOUNT=$(echo "$ZONE" | jq_ 'd[0]["account"]["id"]')
echo "zone $DOMAIN ok"

# Access: only the listed people reach the console, with a one-time code by email.
ACCESS=1
if ! APPS=$(cf GET "/accounts/$ACCOUNT/access/apps" 2>/tmp/cf-access.err); then
  ACCESS=0
  echo "access is not enabled on this account: ops.$DOMAIN stays unrouted until it is (Zero Trust > enable, then re-run)" >&2
fi
if [ "$ACCESS" = 1 ]; then
APP=$(echo "$APPS" | jq_ "next((a['id'] for a in d if a.get('domain')=='ops.$DOMAIN'), '')")
if [ -z "$APP" ]; then
  APP=$(cf POST "/accounts/$ACCOUNT/access/apps" "{\"name\":\"Agentgrid Ops\",\"domain\":\"ops.$DOMAIN\",\"type\":\"self_hosted\",\"session_duration\":\"24h\"}" | jq_ 'd["id"]')
fi
INCLUDE=$(python3 -c "import json,os; print(json.dumps([{'email': {'email': e.strip()}} for e in os.environ['OPS_EMAILS'].split(',') if e.strip()]))")
POL=$(cf GET "/accounts/$ACCOUNT/access/apps/$APP/policies" | jq_ 'd[0]["id"] if d else ""')
pbody="{\"name\":\"Operators\",\"decision\":\"allow\",\"include\":$INCLUDE,\"precedence\":1}"
if [ -z "$POL" ]; then cf POST "/accounts/$ACCOUNT/access/apps/$APP/policies" "$pbody" >/dev/null; else cf PUT "/accounts/$ACCOUNT/access/apps/$APP/policies/$POL" "$pbody" >/dev/null; fi
echo "access login set on ops.$DOMAIN"
fi


# The tunnel, created once, managed from Cloudflare (config_src=cloudflare).
TID=$(cf GET "/accounts/$ACCOUNT/cfd_tunnel?name=agentgrid&is_deleted=false" | jq_ 'd[0]["id"] if d else ""')
if [ -z "$TID" ]; then
  TID=$(cf POST "/accounts/$ACCOUNT/cfd_tunnel" '{"name":"agentgrid","config_src":"cloudflare"}' | jq_ 'd["id"]')
  echo "tunnel created"
fi
cf PUT "/accounts/$ACCOUNT/cfd_tunnel/$TID/configurations" "$(python3 -c "import json; print(json.dumps({'config': {'ingress': [
  {'hostname': 'app.$DOMAIN', 'service': 'http://psp-alpha:9000'},
] + ([{'hostname': 'ops.$DOMAIN', 'service': 'http://backoffice:8090'}] if '$ACCESS' == '1' else []) + [
  {'hostname': 'wa.$DOMAIN', 'service': 'http://psp-alpha:9100'},
  {'service': 'http_status:404'}]}}))")" >/dev/null
echo "tunnel routes set: app, wa$([ "$ACCESS" = 1 ] && echo ', ops')"

# DNS: each name a proxied CNAME to the tunnel.
for name in app ops wa; do
  fq="$name.$DOMAIN"
  rec=$(cf GET "/zones/$ZONE_ID/dns_records?name=$fq" | jq_ 'd[0]["id"] if d else ""')
  body="{\"type\":\"CNAME\",\"name\":\"$fq\",\"content\":\"$TID.cfargotunnel.com\",\"proxied\":true}"
  if [ -z "$rec" ]; then cf POST "/zones/$ZONE_ID/dns_records" "$body" >/dev/null; else cf PUT "/zones/$ZONE_ID/dns_records/$rec" "$body" >/dev/null; fi
done
echo "dns set: app, ops, wa"

# The tunnel's token, for the server's cloudflared.
TOKEN=$(cf GET "/accounts/$ACCOUNT/cfd_tunnel/$TID/token" | jq_ 'd')
touch credentials/prod.env && chmod 600 credentials/prod.env
grep -v '^CLOUDFLARE_TUNNEL_TOKEN=' credentials/prod.env > credentials/prod.env.new || true
echo "CLOUDFLARE_TUNNEL_TOKEN=$TOKEN" >> credentials/prod.env.new
mv credentials/prod.env.new credentials/prod.env
echo "tunnel token saved to credentials/prod.env"
