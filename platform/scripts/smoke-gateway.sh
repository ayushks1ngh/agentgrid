#!/bin/sh
# Brings up the PSP and what it needs (switch, two banks, Postgres), runs every merchant-gateway flow over
# HTTP, prints PASS or FAIL for each, and tears everything down. It checks what the services say, not how
# the pages look: open docs/MANUAL_TEST.md for the part that needs a browser.
#   make smoke-gateway
set -u
cd "$(dirname "$0")/../.."
export PSP_PORT=${PSP_PORT:-19000} SWITCH_PORT=${SWITCH_PORT:-18090} BACKOFFICE_PORT=${BACKOFFICE_PORT:-18091} ADMIN_TOKEN=smoke-admin
C="docker compose -f platform/compose/docker-compose.yml"
P="http://localhost:$PSP_PORT"
KEY="dev-shop-key"
fails=0; total=0
ok()   { total=$((total+1)); printf 'PASS  %s\n' "$1"; }
bad()  { total=$((total+1)); fails=$((fails+1)); printf 'FAIL  %s\n' "$1"; }
check() { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1 (got '$2', want '$3')"; fi; }
has()  { case "$2" in *"$3"*) ok "$1";; *) bad "$1 (no '$3' in: $(printf %s "$2" | head -c 160))";; esac; }
code() { curl -s -o /dev/null -w '%{http_code}' "$@"; }
cleanup() {
  $C down -v --remove-orphans >/dev/null 2>&1
  docker images --format '{{.Repository}}:{{.Tag}}' | grep -E '^openupi' | xargs -r docker rmi >/dev/null 2>&1
}
trap cleanup EXIT

echo "starting the stack (the first run builds images)…"
$C up -d --build backoffice psp-alpha >/dev/null 2>&1 || { echo "FAIL  the stack did not start"; exit 1; }
for i in $(seq 1 60); do [ "$(code "$P/api/config")" = 200 ] && break; sleep 1; done
sleep 3

H="Authorization: Bearer $KEY"
O=$(curl -s -X POST "$P/gw/v1/orders" -H "$H" -d '{"orderId":"SMOKE-1","amount":"40.00"}')
ID=$(printf %s "$O" | grep -o 'order_[0-9a-f]*' | head -1)
has "create an order" "$O" '"status":"CREATED"'
check "the same order again is the same order" "$(curl -s -X POST "$P/gw/v1/orders" -H "$H" -d '{"orderId":"SMOKE-1","amount":"40.00"}' | grep -o 'order_[0-9a-f]*' | head -1)" "$ID"
check "another amount for it is refused" "$(code -X POST "$P/gw/v1/orders" -H "$H" -d '{"orderId":"SMOKE-1","amount":"41.00"}')" 409
check "no key is refused" "$(code -X POST "$P/gw/v1/orders" -d '{"orderId":"X","amount":"1"}')" 401
check "the checkout page is served" "$(code "$P/checkout/$ID")" 200
check "the checkout script is served" "$(code "$P/sdk/pay.js")" 200
check "the shop console is served" "$(code "$P/console")" 200
has "pay the order through the switch and the banks" "$(curl -s -X POST "$P/gw/v1/public/orders/$ID/pay" -d '{"from":"alice@alpha","pin":"1234"}')" '"status":"PAID"'
check "paying again is refused" "$(code -X POST "$P/gw/v1/public/orders/$ID/pay" -d '{"from":"alice@alpha","pin":"1234"}')" 409
has "the shop sees it paid" "$(curl -s "$P/gw/v1/orders/$ID" -H "$H")" '"status":"PAID"'
has "a refund with a wrong PIN fails at the bank" "$(curl -s -X POST "$P/gw/v1/orders/$ID/refunds" -H "$H" -d '{"refundId":"S1","amount":"15.00","pin":"0000"}')" '"status":"FAILED"'
has "a refund with the right PIN is processed" "$(curl -s -X POST "$P/gw/v1/orders/$ID/refunds" -H "$H" -d '{"refundId":"S2","amount":"15.00","pin":"1234"}')" '"status":"PROCESSED"'
check "refunding more than was paid is refused" "$(code -X POST "$P/gw/v1/orders/$ID/refunds" -H "$H" -d '{"refundId":"S3","amount":"30.00","pin":"1234"}')" 400
has "the order shows what was refunded" "$(curl -s "$P/gw/v1/orders/$ID" -H "$H")" '"amountRefunded":"15.00"'
has "the shop lists its orders" "$(curl -s "$P/gw/v1/orders?status=paid" -H "$H")" '"orderId":"SMOKE-1"'
L=$(curl -s -X POST "$P/gw/v1/links" -H "$H" -d '{"linkId":"SMOKE-L1","amount":"10.00"}')
LID=$(printf %s "$L" | grep -o 'link_[0-9a-f]*' | head -1)
has "create a payment link" "$L" '"status":"ACTIVE"'
check "opening the link goes to a checkout" "$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' "$P/pay/$LID" | cut -c1-3)" 302
check "the operator summary refuses a shop key" "$(code "$P/gw/ops/summary" -H "$H")" 401
has "the console shows the shop" "$(curl -s "http://localhost:$BACKOFFICE_PORT/api/gateway" -H "Authorization: Bearer $ADMIN_TOKEN")" '"name":"Dev Shop"'
# The shop reconciliation compares the PSP's orders with the switch's events and settlement. The order is new
# (inside the grace), so it must look at it and raise nothing; the differences themselves are tested elsewhere.
RR=$(curl -s -X POST "http://localhost:$BACKOFFICE_PORT/api/shops/reconcile" -H "Authorization: Bearer $ADMIN_TOKEN" -H "X-Admin-User: smoke")
has "the shop reconciliation looks at the orders" "$RR" '"Orders":'
has "and raises nothing for fresh, agreeing orders" "$RR" '"Raised":0'
R=$(curl -s -X POST "$P/gw/v1/keys/rotate" -H "$H" -d '{"graceHours":0}')
NEW=$(printf %s "$R" | grep -o 'gk_[A-Za-z0-9_-]*' | head -1)
has "rotate the key" "$R" '"key":"gk_'
check "the old key stops at once" "$(code "$P/gw/v1/orders" -H "$H")" 401
check "the new key works" "$(code "$P/gw/v1/orders" -H "Authorization: Bearer $NEW")" 200
$C restart psp-alpha >/dev/null 2>&1; sleep 5
check "after a PSP restart the new key still works" "$(code "$P/gw/v1/orders" -H "Authorization: Bearer $NEW")" 200
check "after a PSP restart the old key is still dead" "$(code "$P/gw/v1/orders" -H "$H")" 401
has "after a PSP restart the order is still paid" "$(curl -s "$P/gw/v1/orders/$ID" -H "Authorization: Bearer $NEW")" '"status":"PAID"'

echo
if [ "$fails" = 0 ]; then echo "all $total checks passed"; else echo "$fails of $total checks FAILED"; fi
exit $((fails > 0))
