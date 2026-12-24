package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ayushks1ngh/npci/agent/audit"
	"github.com/ayushks1ngh/npci/agent/mcp"
	"github.com/ayushks1ngh/npci/agent/policy"
	"github.com/ayushks1ngh/npci/agent/tools"
)

// The merchant MCP server (ADR-077). A shop's own AI tools (an assistant, a spreadsheet
// agent, an app) connect to /mcp with a restricted key or an app's token. It is the
// operator's MCP server (agent/mcp) with a shop policy: reading needs orders:read, and every
// change is a proposal a person decides in the console: a refund joins the two-person queue
// (ADR-047), a rule is saved switched off (ADR-070). No tool acts by itself, none is in
// authorisation (ADR-007), and every call, allowed or refused, is in the shop's audit.

// mcpScopes is the scope each merchant tool needs.
var mcpScopes = map[string]string{
	"list_orders": "orders:read", "get_order": "orders:read", "sales_summary": "orders:read", "attention": "orders:read",
	"propose_refund": "refunds:write", "propose_rule": "orders:write",
	"propose_bill_payment": "bills:write", "cash_forecast": "orders:read",
}

// shopPolicy authenticates a shop's key and authorises by its scopes. Only restricted keys
// and app tokens: a full key belongs on the shop's server, not in an AI tool.
type shopPolicy struct {
	a  *App
	mu sync.Mutex
	by map[string]Merchant // identity id -> the shop, its mode and the key's scopes
}

func (p *shopPolicy) Authenticate(_ context.Context, credential string) (policy.Identity, error) {
	m, ok := p.a.merchantByKey(credential)
	if !ok || m.Scopes == nil {
		return policy.Identity{}, policy.ErrUnauthenticated
	}
	mode := "live"
	if m.Mode == "test" {
		mode = "test"
	}
	id := "shop:" + m.ID + ":" + mode + ":" + m.KeyID
	p.mu.Lock()
	if p.by == nil {
		p.by = map[string]Merchant{}
	}
	p.by[id] = m
	p.mu.Unlock()
	return policy.Identity{ID: id, Level: policy.L2}, nil
}

func (p *shopPolicy) Authorize(_ context.Context, id policy.Identity, tool string, effect policy.Effect) error {
	if effect == policy.Act {
		return errors.New("policy: a shop's tools propose; a person acts")
	}
	m, ok := p.shop(id.ID)
	if !ok {
		return policy.ErrUnauthenticated
	}
	need := mcpScopes[tool]
	for _, s := range m.Scopes {
		if s == need && need != "" {
			return nil
		}
	}
	return fmt.Errorf("policy: this key needs the %s scope for %s", need, tool)
}

func (p *shopPolicy) shop(id string) (Merchant, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m, ok := p.by[id]
	return m, ok
}

// shopAudit keeps the latest calls per shop, for the console.
type shopAudit struct {
	mu sync.Mutex
	by map[string][]audit.Record
}

func (s *shopAudit) Write(r audit.Record) error {
	parts := strings.SplitN(r.Agent, ":", 3)
	if len(parts) < 2 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.by == nil {
		s.by = map[string][]audit.Record{}
	}
	l := append(s.by[parts[1]], r)
	if len(l) > 200 {
		l = l[len(l)-200:]
	}
	s.by[parts[1]] = l
	return nil
}

func (s *shopAudit) list(shop string) []audit.Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]audit.Record, 0, len(s.by[shop]))
	for i := len(s.by[shop]) - 1; i >= 0; i-- {
		out = append(out, s.by[shop][i])
	}
	return out
}

// merchantMCP builds the server once.
func (a *App) merchantMCP() *mcp.Server {
	a.mcpOnce.Do(func() {
		pol := &shopPolicy{a: a}
		reg := tools.NewRegistry()
		caller := func(ctx context.Context) (*shopTools, Merchant, error) {
			m, ok := pol.shop(tools.AgentFrom(ctx))
			if !ok {
				return nil, Merchant{}, errors.New("no shop")
			}
			return &shopTools{a: a, m: m}, m, nil
		}
		// The read tools are the owner assistant's (ADR-072), fixed to the key's shop and mode.
		for _, spec := range (&shopTools{}).Specs(context.Background()) {
			name := spec.Name
			_ = reg.Register(tools.Tool{Name: name, Description: spec.Description, Schema: spec.Schema, Effect: policy.Read,
				Run: func(ctx context.Context, args json.RawMessage) (any, error) {
					t, _, err := caller(ctx)
					if err != nil {
						return nil, err
					}
					out, _, err := t.Call(ctx, name, args)
					return out, err
				}})
		}
		_ = reg.Register(tools.Tool{Name: "propose_refund", Effect: policy.Propose,
			Description: "Propose a refund of one of the shop's paid orders. It is not made: it waits in the console for a person to approve it with the shop's PIN.",
			Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"required":["order","reason"],"properties":{"order":{"type":"string","maxLength":64},"amount":{"type":"string","maxLength":14},"reason":{"type":"string","maxLength":100}}}`),
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				t, m, err := caller(ctx)
				if err != nil {
					return nil, err
				}
				var in struct{ Order, Amount, Reason string }
				d := json.NewDecoder(strings.NewReader(string(args)))
				d.DisallowUnknownFields()
				if err := d.Decode(&in); err != nil || strings.TrimSpace(in.Reason) == "" {
					return nil, tools.ErrBadArgs
				}
				o, ok := t.find(strings.TrimSpace(in.Order))
				if !ok || o.Status != "PAID" {
					return nil, errors.New("no paid order of this shop has that reference")
				}
				amt := o.Amount - o.refunded()
				if strings.TrimSpace(in.Amount) != "" {
					if amt, err = ParseMoney(currencyOf(o.Currency), in.Amount); err != nil {
						return nil, err
					}
				}
				req, err := a.RequestRefund(m, o.ID, RefundInput{RefundID: "agent_" + randHex(8), Reason: "Proposed by an AI tool: " + text(in.Reason, 60)}, amt, "agent:"+m.KeyID)
				if err != nil {
					return nil, err
				}
				return map[string]any{"proposed": true, "id": req.ID, "amount": FormatMoney(o.Currency, amt), "note": "Waiting for a person to approve it in the console; nothing has been refunded."}, nil
			}})
		_ = reg.Register(tools.Tool{Name: "propose_rule", Effect: policy.Propose,
			Description: "Propose a rule for the shop (ADR-070 shape: when, then). It is saved switched off; a person reads it and turns it on.",
			Schema:      json.RawMessage(`{"type":"object","required":["name","when","then"],"properties":{"name":{"type":"string","maxLength":50},"when":{"type":"object"},"then":{"type":"object"}}}`),
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				_, m, err := caller(ctx)
				if err != nil {
					return nil, err
				}
				var r ShopRule
				if err := json.Unmarshal(args, &r); err != nil {
					return nil, tools.ErrBadArgs
				}
				r.ID, r.Enabled, r.Name = "", false, "Proposed: "+strings.TrimSpace(r.Name)
				got, err := a.SaveRule(m, r)
				if err != nil {
					return nil, err
				}
				return map[string]any{"proposed": true, "id": got.ID, "enabled": false, "note": "Saved switched off; a person turns it on in the console."}, nil
			}})
		// The books (ADR-092): an agent adds a bill to pay; a named person pays it with the shop's PIN.
		_ = reg.Register(tools.Tool{Name: "propose_bill_payment", Effect: policy.Propose,
			Description: "Add a bill the shop owes a vendor. It is not paid: an owner or finance person pays it in the console with the shop's PIN, or declines it.",
			Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"required":["vendor","payTo","amount","due"],"properties":{"vendor":{"type":"string","maxLength":80},"payTo":{"type":"string","maxLength":256},"amount":{"type":"string","maxLength":14},"due":{"type":"string","maxLength":10},"note":{"type":"string","maxLength":140}}}`),
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				_, m, err := caller(ctx)
				if err != nil {
					return nil, err
				}
				var in ShopBillInput
				d := json.NewDecoder(strings.NewReader(string(args)))
				d.DisallowUnknownFields()
				if err := d.Decode(&in); err != nil {
					return nil, tools.ErrBadArgs
				}
				b, err := a.AddBill(m, in, "agent:"+m.KeyID)
				if err != nil {
					return nil, err
				}
				return map[string]any{"proposed": true, "id": b.ID, "note": "Waiting in the console for an owner or finance person to pay it with the shop's PIN."}, nil
			}})
		_ = reg.Register(tools.Tool{Name: "cash_forecast", Effect: policy.Read,
			Description: "The next 14 days of money expected in and out (invoices, subscriptions, usual takings, bills due), and flags about anything unusual. Amounts in paise.",
			Schema:      json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{}}`),
			Run: func(ctx context.Context, _ json.RawMessage) (any, error) {
				_, m, err := caller(ctx)
				if err != nil {
					return nil, err
				}
				return a.ForecastFor(m), nil
			}})
		a.mcpSrv = &mcp.Server{Tools: reg, Policy: pol, Audit: &a.mcpAudit, Now: a.now, Timeout: 10 * time.Second}
	})
	return a.mcpSrv
}

func (a *App) merchantMCPRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.Handle("POST /mcp", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { a.merchantMCP().ServeHTTP(w, r) }))
	mux.HandleFunc("GET /gw/v1/agent/audit", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		writeJSON(w, 200, map[string]any{"calls": a.mcpAudit.list(m.ID)})
	})
}
