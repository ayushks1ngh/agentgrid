"""Agentgrid server SDK for Python 3.8+. Standard library only.

Use it on your server: it holds your API key and webhook secret. The same cases as every
Agentgrid SDK are in sdk/conformance/vectors.json.
"""
import hashlib
import hmac
import json
import re
import time
import urllib.error
import urllib.parse
import urllib.request

__all__ = ["GatewayClient", "GatewayError", "to_rupees"]


class GatewayError(Exception):
    def __init__(self, message, status=0, code="", body=None):
        super().__init__(message)
        self.status = status  # HTTP status, 0 when the request never got an answer
        self.code = code      # the gateway's code, or one of ours (BAD_AMOUNT, BAD_SIGNATURE, STALE, BAD_CONFIG, NETWORK)
        self.body = body


_RUPEES = re.compile(r"^\d+(\.\d{1,2})?$")


def to_rupees(amount):
    """"499", 499, "499.5" -> "499.00". More than two decimals is refused rather than rounded."""
    s = str(amount).strip()
    if not _RUPEES.match(s):
        raise GatewayError("amount must be rupees with at most two decimals, got %r" % (amount,), code="BAD_AMOUNT")
    r, _, p = s.partition(".")
    return "%s.%s" % (r, p.ljust(2, "0"))


def _q(s):
    return urllib.parse.quote(str(s), safe="")


def _clean(d):
    return {k: v for k, v in d.items() if v is not None}


class GatewayClient:
    def __init__(self, base_url, api_key, webhook_secret="", timeout=15.0, version=None):
        if not base_url:
            raise GatewayError("base_url is required", code="BAD_CONFIG")
        if not api_key:
            raise GatewayError("api_key is required", code="BAD_CONFIG")
        self.base_url = base_url.rstrip("/")
        self.api_key = api_key
        self.webhook_secret = webhook_secret
        self.timeout = timeout
        self.version = version  # pin an API version, like "2026-10-31"

    def _call(self, method, path, body=None):
        data = None if body is None else json.dumps(_clean(body)).encode()
        req = urllib.request.Request(self.base_url + path, data=data, method=method)
        req.add_header("Authorization", "Bearer " + self.api_key)
        if data is not None:
            req.add_header("Content-Type", "application/json")
        if self.version:
            req.add_header("OpenUPI-Version", self.version)
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as r:
                raw = r.read()
        except urllib.error.HTTPError as e:
            raw = e.read()
            try:
                j = json.loads(raw)
            except ValueError:
                j = None
            raise GatewayError((j or {}).get("error") or e.reason or "request failed", status=e.code, code=(j or {}).get("code", ""), body=j)
        except (urllib.error.URLError, OSError) as e:
            raise GatewayError("could not reach the gateway: %s" % e, code="NETWORK")
        return json.loads(raw) if raw else None

    def create_order(self, order_id, amount, note=None, ttl_seconds=None, return_url=None, metadata=None):
        """Make an order. The same order_id and amount returns the same order, so retrying after a timeout is safe."""
        return self._call("POST", "/gw/v1/orders", {"orderId": order_id, "amount": to_rupees(amount), "note": note,
                                                     "ttlSeconds": ttl_seconds, "returnUrl": return_url, "metadata": metadata})

    def get_order(self, id):
        return self._call("GET", "/gw/v1/orders/" + _q(id))

    def list_orders(self, status=None, limit=None):
        q = urllib.parse.urlencode(_clean({"status": status, "limit": limit}))
        return self._call("GET", "/gw/v1/orders" + ("?" + q if q else ""))["orders"]

    def cancel_order(self, id):
        return self._call("POST", "/gw/v1/orders/%s/cancel" % _q(id), {})

    def refund(self, id, refund_id, pin, amount=None, reason=None):
        """Needs the shop's UPI PIN, used once and never stored: for a person at a dashboard, not a script."""
        return self._call("POST", "/gw/v1/orders/%s/refunds" % _q(id), {"refundId": refund_id, "amount": None if amount is None else to_rupees(amount), "reason": reason, "pin": pin})

    def create_link(self, link_id, amount, note=None, ttl_seconds=None):
        return self._call("POST", "/gw/v1/links", {"linkId": link_id, "amount": to_rupees(amount), "note": note, "ttlSeconds": ttl_seconds})

    def list_links(self):
        return self._call("GET", "/gw/v1/links")["links"]

    def cancel_link(self, id):
        return self._call("POST", "/gw/v1/links/%s/cancel" % _q(id), {})

    def list_webhooks(self, status=None):
        return self._call("GET", "/gw/v1/webhooks" + ("?status=" + _q(status) if status else ""))["webhooks"]

    def resend_webhook(self, order_id, delivery_id):
        return self._call("POST", "/gw/v1/orders/%s/webhooks/%s/resend" % (_q(order_id), _q(delivery_id)), {})

    def test_webhook(self):
        return self._call("POST", "/gw/v1/webhooks/test", {})

    def list_keys(self):
        return self._call("GET", "/gw/v1/keys")["keys"]

    def rotate_key(self, grace_hours=None):
        return self._call("POST", "/gw/v1/keys/rotate", {"graceHours": grace_hours})

    def verify_webhook(self, raw_body, headers, tolerance_seconds=300, now=None):
        """Check a webhook and return the event. Pass the RAW body bytes and the request headers.
        Raises GatewayError with code BAD_SIGNATURE, STALE or BAD_CONFIG. A valid signature proves who sent
        it, not that money arrived: confirm with get_order before you ship, and deduplicate on deliveryId."""
        if not self.webhook_secret:
            raise GatewayError("webhook_secret is required to verify webhooks", code="BAD_CONFIG")
        h = {k.lower(): v for k, v in headers.items()}
        sig, ts = h.get("x-gateway-signature-v2"), h.get("x-gateway-timestamp")
        if not sig or not ts:
            raise GatewayError("missing signature headers", code="BAD_SIGNATURE")
        body = raw_body if isinstance(raw_body, bytes) else str(raw_body).encode()
        want = hmac.new(self.webhook_secret.encode(), ts.encode() + b"." + body, hashlib.sha256).digest()
        try:
            got = bytes.fromhex(sig)
        except ValueError:
            raise GatewayError("signature does not match", code="BAD_SIGNATURE")
        if not hmac.compare_digest(got, want):
            raise GatewayError("signature does not match", code="BAD_SIGNATURE")
        current = time.time() if now is None else now
        try:
            age = abs(current - float(ts))
        except ValueError:
            raise GatewayError("the webhook timestamp is not a number", code="BAD_SIGNATURE")
        if age > tolerance_seconds:
            raise GatewayError("the webhook timestamp is too old or too new", code="STALE")
        try:
            return json.loads(body)
        except ValueError:
            raise GatewayError("the webhook body is not JSON", code="BAD_SIGNATURE")


# ---- Agentgrid for AI agents (ADR-087 to ADR-091) ----
# An agent pays from the reserve its payer blocked at their bank; every request is signed with the
# agent's Ed25519 key, and the payer's bank checks every payment. Signing needs the optional
# "cryptography" package (pip install agentgrid-pay[agent]); the rest of this module needs nothing.

import base64 as _b64
import os as _os


def _b64u(b):
    return _b64.urlsafe_b64encode(b).rstrip(b"=").decode()


def _unb64u(s):
    s = s.strip()
    return _b64.urlsafe_b64decode(s + "=" * (-len(s) % 4))


def agent_signing_string(method, path, timestamp, nonce, body):
    """The exact text an agent signs (see agentgrid.md)."""
    body = body if isinstance(body, bytes) else (body or "").encode()
    return "\n".join(["agentgrid-v1", method, path, str(timestamp), nonce, hashlib.sha256(body).hexdigest()])


def _ed25519():
    try:
        from cryptography.hazmat.primitives.asymmetric import ed25519
        return ed25519
    except ImportError:  # pragma: no cover
        raise GatewayError("agent signing needs the cryptography package: pip install 'agentgrid-pay[agent]'", code="BAD_CONFIG")


def agent_public_key(seed_b64u):
    """The public half of a 32-byte Ed25519 seed (base64url), to give the payer."""
    from cryptography.hazmat.primitives import serialization
    k = _ed25519().Ed25519PrivateKey.from_private_bytes(_unb64u(seed_b64u))
    return _b64u(k.public_key().public_bytes(serialization.Encoding.Raw, serialization.PublicFormat.Raw))


class AgentClient:
    """An AI agent that pays from its reserve. key is a 32-byte Ed25519 seed in base64url."""

    def __init__(self, base_url, agent_id, key, timeout=15.0):
        if not base_url or not agent_id or not key:
            raise GatewayError("base_url, agent_id and key are required", code="BAD_CONFIG")
        self.base_url, self.agent_id, self.timeout = base_url.rstrip("/"), agent_id, timeout
        self._key = _ed25519().Ed25519PrivateKey.from_private_bytes(_unb64u(key))

    def _call(self, method, path, body=None):
        raw = b"" if body is None else json.dumps(body, separators=(",", ":")).encode()
        ts, nonce = int(time.time()), _b64u(_os.urandom(18))
        sig = self._key.sign(agent_signing_string(method, path, ts, nonce, raw).encode())
        req = urllib.request.Request(self.base_url + path, data=raw or None, method=method)
        for k, v in (("Content-Type", "application/json"), ("Agent-Id", self.agent_id), ("Agent-Timestamp", str(ts)), ("Agent-Nonce", nonce), ("Agent-Signature", _b64u(sig))):
            req.add_header(k, v)
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as r:
                return r.status, json.loads(r.read() or b"null")
        except urllib.error.HTTPError as e:
            try:
                j = json.loads(e.read())
            except ValueError:
                j = None
            raise GatewayError((j or {}).get("error") or e.reason or "request failed", status=e.code, body=j)
        except (urllib.error.URLError, OSError) as e:
            raise GatewayError("could not reach the PSP: %s" % e, code="NETWORK")

    def pay(self, to, amount, idempotency_key, note=""):
        """Pay a UPI address. Above the cap the answer is {"state": "NEEDS_APPROVAL", "approval": ...}."""
        if not idempotency_key:
            raise GatewayError("idempotency_key is required: a new one per purchase, the same one to retry", code="BAD_REQUEST")
        return self._call("POST", "/agent/v1/pay", {"to": to, "amount": to_rupees(amount), "note": note, "idempotencyKey": idempotency_key})[1]

    def pay_order(self, order_id):
        return self._call("POST", "/agent/v1/checkout", {"orderId": order_id})[1]

    def reserve(self):
        return self._call("GET", "/agent/v1/reserve")[1]

    def approval(self, approval_id):
        return self._call("GET", "/agent/v1/approvals/" + urllib.parse.quote(approval_id, safe=""))[1]

    def make_token(self, payee, amount, minutes=15):
        return self._call("POST", "/agent/v1/tokens", {"payee": payee, "amount": to_rupees(amount), "minutes": minutes})[1]

    def pay_api_call(self, pay_to, amount, resource, nonce):
        """Pay an API's 402 requirement; returns the value for the X-Payment header."""
        status, data = self._call("POST", "/agent/v1/x402/pay", {"payTo": pay_to, "amount": amount, "resource": resource, "nonce": nonce})
        if status != 200:
            raise GatewayError("the payment did not go through", status=status, body=data)
        return data["header"]

    def x402_authorize(self, payment_required):
        """x402 version 2 (ADR-099): the PAYMENT-SIGNATURE header value for a 402's decoded
        PAYMENT-REQUIRED. Nothing is paid until the API settles it, once."""
        return self._call("POST", "/agent/v1/x402/v2/authorize", {"paymentRequired": payment_required})[1]["header"]

    def pay_cart_mandate(self, cart_mandate, payment_mandate_id=None):
        """AP2 (ADR-099): pay a shop's CartMandate; returns {"payment_mandate": ..., "order": ...}."""
        body = {"cart_mandate": cart_mandate}
        if payment_mandate_id:
            body["payment_mandate_id"] = payment_mandate_id
        return self._call("POST", "/agent/v1/ap2/pay", body)[1]

    def intent_mandate(self):
        """AP2: this agent's reserve as an IntentMandate, with the PSP's attestation (a JWT)."""
        return self._call("GET", "/agent/v1/ap2/intent")[1]


def verify_psp_jwt(token, psp_record_key, now=None):
    """Check a JWT the PSP signed (an AP2 merchant_authorization, user_authorization or
    attestation) against its record key; returns the claims. An expired one is refused."""
    from cryptography.exceptions import InvalidSignature
    parts = str(token).split(".")
    if len(parts) != 3:
        raise GatewayError("not a compact JWT", code="BAD_SIGNATURE")
    if json.loads(_unb64u(parts[0])).get("alg") != "EdDSA":
        raise GatewayError("the JWT is not EdDSA", code="BAD_SIGNATURE")
    try:
        _ed25519().Ed25519PublicKey.from_public_bytes(_unb64u(psp_record_key)).verify(_unb64u(parts[2]), (parts[0] + "." + parts[1]).encode())
    except InvalidSignature:
        raise GatewayError("the JWT is not signed by this PSP", code="BAD_SIGNATURE")
    claims = json.loads(_unb64u(parts[1]))
    if isinstance(claims.get("exp"), (int, float)) and (now if now is not None else time.time()) >= claims["exp"]:
        raise GatewayError("the JWT has expired", code="STALE")
    return claims


def agent_tools(client):
    """The agent's payment tools as plain dicts: name, description, parameters (JSON Schema) and
    run(**args). Every tool pays from the reserve the payer's bank holds and checks."""
    def obj(props, required=None):
        return {"type": "object", "properties": props, "required": list(props) if required is None else required, "additionalProperties": False}
    s = lambda d: {"type": "string", "description": d}
    return [
        {"name": "reserve_status", "description": "How much this agent may still spend, the per-payment cap, the allowed payees and the end date (paise). Check before buying.",
         "parameters": obj({}), "run": lambda **a: client.reserve()},
        {"name": "pay", "description": "Pay a UPI address from the reserve. A new idempotency_key per purchase, the same to retry. Above the cap the answer is NEEDS_APPROVAL: tell the person, check approval_status later.",
         "parameters": obj({"to": s("UPI address, name@bank"), "amount": s('Rupees, such as "49.00"'), "idempotency_key": s("New per purchase; the same to retry"), "note": s("What it is for")}, ["to", "amount", "idempotency_key"]),
         "run": lambda **a: client.pay(a["to"], a["amount"], a["idempotency_key"], a.get("note", ""))},
        {"name": "pay_order", "description": "Pay a shop's checkout order by its id (order_...).", "parameters": obj({"order_id": s("order_...")}),
         "run": lambda **a: client.pay_order(a["order_id"])},
        {"name": "pay_cart_mandate", "description": "Pay an AP2 CartMandate a shop gave you. Returns the AP2 PaymentMandate: keep it as the receipt.",
         "parameters": obj({"cart_mandate": {"type": "object", "description": "The CartMandate, as the shop gave it"}}), "run": lambda **a: client.pay_cart_mandate(a["cart_mandate"])},
        {"name": "make_payment_token", "description": "A one-time token for one payee and one exact amount, up to 60 minutes, for a shop's checkout (such as an ACP payment_data.token).",
         "parameters": obj({"payee": s("UPI address of the shop"), "amount": s("Rupees, exactly the total")}), "run": lambda **a: client.make_token(a["payee"], a["amount"])},
        {"name": "approval_status", "description": "Whether the payer approved a purchase that was waiting for them.",
         "parameters": obj({"approval_id": s("From a NEEDS_APPROVAL answer")}), "run": lambda **a: client.approval(a["approval_id"])},
    ]


def langchain_tools(client):
    """The tools for LangChain (langchain-core): a list of StructuredTool. Needs langchain-core."""
    try:
        from langchain_core.tools import StructuredTool
    except ImportError:  # pragma: no cover
        raise GatewayError("LangChain tools need langchain-core: pip install langchain-core", code="BAD_CONFIG")
    out = []
    for t in agent_tools(client):
        run = t["run"]
        out.append(StructuredTool.from_function(func=lambda _run=run, **a: json.dumps(_run(**a)), name=t["name"], description=t["description"], args_schema=t["parameters"]))
    return out


def verify_receipt(receipt, psp_record_key):
    """Check a pay-per-call receipt (the X-Payment value or a dict) against the PSP's record key.
    The API must still check payTo, the amount, the resource and that the nonce is its own, once."""
    from cryptography.exceptions import InvalidSignature
    r = json.loads(_unb64u(receipt)) if isinstance(receipt, str) else receipt
    rec = _unb64u(r["record"])
    try:
        _ed25519().Ed25519PublicKey.from_public_bytes(_unb64u(psp_record_key)).verify(_unb64u(r["signature"]), rec)
    except InvalidSignature:
        raise GatewayError("the receipt is not signed by this PSP", code="BAD_SIGNATURE")
    paid = json.loads(rec)
    if paid.get("type") != "x402-receipt":
        raise GatewayError("not a pay-per-call receipt", code="BAD_SIGNATURE")
    return paid
