package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ayushks1ngh/npci/agent/audit"
	"github.com/ayushks1ngh/npci/agent/mcp"
	"github.com/ayushks1ngh/npci/agent/policy"
	"github.com/ayushks1ngh/npci/agent/tools"
)

// The payer agents' MCP server (ADR-091): any MCP client (Claude Code, Cursor, an agent framework)
// spends from the reserve its payer gave it, with the access token shown at registration, at
// POST /agent/mcp. The tools that pay act only inside that reserve, which the payer's bank holds
// and checks on every payment; the token adds nothing the reserve does not already allow. Every
// call, allowed or refused, is kept with the agent's evidence.

const agentMandate = "the reserve its payer blocked at their bank with their UPI PIN, which the bank checks on every payment"

type payerAgentPolicy struct {
	a  *App
	mu sync.Mutex
	by map[string]AgentReg
}

func (p *payerAgentPolicy) Authenticate(_ context.Context, credential string) (policy.Identity, error) {
	if !strings.HasPrefix(credential, "aat_") {
		return policy.Identity{}, policy.ErrUnauthenticated
	}
	h := tokenHash(credential)
	p.a.agents.mu.Lock()
	p.a.agents.init()
	var found *AgentReg
	for _, r := range p.a.agents.m {
		if r.TokenHash == h && !r.Revoked {
			cp := *r
			found = &cp
		}
	}
	p.a.agents.mu.Unlock()
	if found == nil {
		return policy.Identity{}, policy.ErrUnauthenticated
	}
	p.mu.Lock()
	if p.by == nil {
		p.by = map[string]AgentReg{}
	}
	p.by[found.ID] = *found
	p.mu.Unlock()
	return policy.Identity{ID: found.ID, Level: policy.L2}, nil
}

func (p *payerAgentPolicy) Authorize(_ context.Context, id policy.Identity, _ string, _ policy.Effect) error {
	reg, ok := p.a.agents.get(id.ID)
	if !ok || reg.Revoked {
		return policy.ErrUnauthenticated // stopped since it connected: refused at once
	}
	return nil
}

// agentEvidence keeps each MCP call with the agent's sealed evidence.
type agentEvidence struct{ a *App }

func (e agentEvidence) Write(r audit.Record) error {
	rec := e.a.seal(map[string]any{"type": "agent-mcp-call", "agent": r.Agent, "tool": r.Tool, "argsSha256": r.ArgsSHA256, "outcome": r.Outcome, "reason": r.Reason, "at": r.At})
	x := &e.a.agentX
	x.mu.Lock()
	defer x.mu.Unlock()
	x.init()
	l := append(x.requests[r.Agent], rec)
	if len(l) > 500 {
		l = l[len(l)-500:]
	}
	x.requests[r.Agent] = l
	return nil
}

func decodeArgs(args json.RawMessage, v any) error {
	d := json.NewDecoder(strings.NewReader(string(args)))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return tools.ErrBadArgs
	}
	return nil
}

func (a *App) payerAgentMCP() *mcp.Server {
	a.agentMCPOnce.Do(func() {
		pol := &payerAgentPolicy{a: a}
		reg := tools.NewRegistry()
		who := func(ctx context.Context) (AgentReg, error) {
			r, ok := a.agents.get(tools.AgentFrom(ctx))
			if !ok || r.Revoked {
				return AgentReg{}, errors.New("this agent was stopped by its payer")
			}
			return r, nil
		}
		_ = reg.Register(tools.Tool{Name: "reserve_status", Effect: policy.Read,
			Description: "What this agent may still spend: the amount left, the most per payment, the payees allowed and when the reserve ends. Amounts are in paise.",
			Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{}}`),
			Run: func(ctx context.Context, _ json.RawMessage) (any, error) {
				r, err := who(ctx)
				if err != nil {
					return nil, err
				}
				v := a.agentView(ctx, r)
				return map[string]any{"remaining": v.Remaining, "spent": v.Spent, "perPayment": v.PerPayment, "payees": v.Payees, "expires": time.Unix(v.Expires, 0), "status": v.Status}, nil
			}})
		_ = reg.Register(tools.Tool{Name: "approval_status", Effect: policy.Read,
			Description: "Whether the payer approved a purchase that was waiting for them.",
			Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"required":["id"],"properties":{"id":{"type":"string","maxLength":64}}}`),
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				r, err := who(ctx)
				if err != nil {
					return nil, err
				}
				var in struct{ ID string }
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				for _, ap := range a.Approvals(r.Payer) {
					if ap.ID == in.ID && ap.Agent == r.ID {
						return ap, nil
					}
				}
				return nil, tools.ErrNotFound
			}})
		mandated := func(t tools.Tool) { _ = reg.RegisterUnderMandate(t, agentMandate) }
		mandated(tools.Tool{Name: "pay", Effect: policy.Act,
			Description: "Pay a UPI address from this agent's reserve. Use a new idempotencyKey for each purchase and the same one to retry. Above the per-payment cap, or to a payee not allowed, it asks the payer instead and returns an approval to check later.",
			Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"required":["to","amount","idempotencyKey"],"properties":{"to":{"type":"string","maxLength":256},"amount":{"type":"string","maxLength":14},"note":{"type":"string","maxLength":100},"idempotencyKey":{"type":"string","maxLength":64}}}`),
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				r, err := who(ctx)
				if err != nil {
					return nil, err
				}
				var in AgentPay
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				p, ap, err := a.agentPayOrAsk(ctx, r, in)
				if err != nil {
					return nil, err
				}
				if ap != nil {
					return map[string]any{"state": "NEEDS_APPROVAL", "approval": *ap, "next": "Tell the person their payer approval is needed; check approval_status later."}, nil
				}
				return p, nil
			}})
		mandated(tools.Tool{Name: "pay_order", Effect: policy.Act,
			Description: "Pay a shop's checkout order (its id from the checkout link, order_...) from this agent's reserve.",
			Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"required":["orderId"],"properties":{"orderId":{"type":"string","maxLength":64}}}`),
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				r, err := who(ctx)
				if err != nil {
					return nil, err
				}
				var in struct{ OrderID string }
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				o, err := a.AgentCheckout(ctx, r, in.OrderID)
				if err != nil {
					return nil, err
				}
				return a.publicOrder(o), nil
			}})
		mandated(tools.Tool{Name: "pay_api_call", Effect: policy.Act,
			Description: "Pay an API that answered 402: pass its payTo, amount, resource and nonce. Returns a receipt; send it to the API in the X-Payment header and retry the call.",
			Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"required":["payTo","amount","resource","nonce"],"properties":{"payTo":{"type":"string","maxLength":256},"amount":{"type":"string","maxLength":14},"resource":{"type":"string","maxLength":1024},"nonce":{"type":"string","maxLength":128}}}`),
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				r, err := who(ctx)
				if err != nil {
					return nil, err
				}
				var in X402Requirement
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				rc, p, err := a.PayPerCall(ctx, r, in)
				if err != nil {
					return nil, err
				}
				if p.State != "SUCCESS" {
					return map[string]any{"paid": false, "payment": p}, nil
				}
				b, _ := json.Marshal(rc)
				return map[string]any{"paid": true, "xPaymentHeader": base64.RawURLEncoding.EncodeToString(b), "payment": p}, nil
			}})
		mandated(tools.Tool{Name: "make_payment_token", Effect: policy.Act,
			Description: "Make a one-time token for one payee and one exact amount, valid for up to 60 minutes, to give a shop's checkout instead of paying directly.",
			Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"required":["payee","amount"],"properties":{"payee":{"type":"string","maxLength":256},"amount":{"type":"string","maxLength":14},"minutes":{"type":"integer","minimum":1,"maximum":60}}}`),
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				r, err := who(ctx)
				if err != nil {
					return nil, err
				}
				var in struct {
					Payee, Amount string
					Minutes       int
				}
				if err := decodeArgs(args, &in); err != nil {
					return nil, err
				}
				return a.IssueAgentToken(r, in.Payee, in.Amount, in.Minutes)
			}})
		// The agent protocols (ADR-099): an AP2 cart, and an x402 v2 402.
		mandated(tools.Tool{Name: "pay_cart_mandate", Effect: policy.Act,
			Description: "Pay an AP2 CartMandate (from a shop's /gw/v1/public/orders/{id}/ap2-cart) from your reserve. Returns the AP2 PaymentMandate to keep as the receipt.",
			Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"required":["cart_mandate"],"properties":{"cart_mandate":{"type":"object"},"payment_mandate_id":{"type":"string","maxLength":64}}}`),
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				r, err := who(ctx)
				if err != nil {
					return nil, err
				}
				var in struct {
					CartMandate      AP2CartMandate `json:"cart_mandate"`
					PaymentMandateID string         `json:"payment_mandate_id"`
				}
				if err := json.Unmarshal(args, &in); err != nil {
					return nil, tools.ErrBadArgs
				}
				pm, o, err := a.PayCartMandate(ctx, r, in.CartMandate, in.PaymentMandateID)
				if err != nil {
					return nil, err
				}
				return map[string]any{"payment_mandate": pm, "orderStatus": o.Status}, nil
			}})
		mandated(tools.Tool{Name: "x402_payment_signature", Effect: policy.Act,
			Description: "For an API that answered 402 with x402 version 2 (a PAYMENT-REQUIRED header): pass the decoded header as paymentRequired. Returns the PAYMENT-SIGNATURE header value. Nothing is paid until the API settles it, once, from your reserve.",
			Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"required":["paymentRequired"],"properties":{"paymentRequired":{"type":"object"}}}`),
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				r, err := who(ctx)
				if err != nil {
					return nil, err
				}
				var in struct {
					PaymentRequired map[string]any `json:"paymentRequired"`
				}
				if err := json.Unmarshal(args, &in); err != nil || in.PaymentRequired == nil {
					return nil, tools.ErrBadArgs
				}
				_, header, err := a.X402Authorize(r, in.PaymentRequired)
				if err != nil {
					return nil, err
				}
				return map[string]any{"paymentSignatureHeader": header}, nil
			}})
		a.agentMCPSrv = &mcp.Server{Tools: reg, Policy: pol, Audit: agentEvidence{a}, Now: a.now, Timeout: 15 * time.Second}
	})
	return a.agentMCPSrv
}

func (a *App) agentMCPRoutes(mux *http.ServeMux) {
	mux.Handle("POST /agent/mcp", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { a.payerAgentMCP().ServeHTTP(w, r) }))
}
