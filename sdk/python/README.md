# agentgrid-pay

Server SDK for the Agentgrid merchant gateway, for Python 3.8+ with the standard library only.
It holds your API key and webhook secret, so use it on your server.

```sh
pip install agentgrid-pay
```

```python
from agentgrid_pay import GatewayClient
gw = GatewayClient("https://pay.example", "gk_test_...", webhook_secret="whsec_...")
order = gw.create_order("ORD-1001", "499.00", note="T-shirt")
# send the customer to order["checkoutUrl"]; in your webhook handler:
event = gw.verify_webhook(request_body_bytes, request_headers)
```

Amounts are rupees with at most two decimals (more is refused, never rounded). The same order id
and amount returns the same order, so retrying is safe. A valid webhook signature proves who sent
it, not that money arrived: confirm with `get_order` before you ship.

Agentgrid is a demo network: demo banks, no real money.

## For AI agents

`pip install "agentgrid-pay[agent]"` adds `AgentClient`, which signs every request with the agent's key and pays from the reserve the payer's bank holds:

```python
from agentgrid_pay import AgentClient, langchain_tools, verify_psp_jwt
agent = AgentClient("https://app.agentgrid.site", agent_id, key)
agent.pay("shop@bank", "49.00", idempotency_key=str(uuid.uuid4()))
agent.pay_cart_mandate(cart_mandate)          # AP2
agent.x402_authorize(payment_required)        # x402 v2: the PAYMENT-SIGNATURE value
tools = langchain_tools(agent)                # pip install "agentgrid-pay[langchain]"
```

