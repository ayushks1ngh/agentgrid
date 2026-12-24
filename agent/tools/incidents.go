package tools

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/agent/policy"
)

type incidentView struct {
	ID, Kind, Subject, Severity, Summary, Status, EscalatedTo string
	Signals                                                   map[string]string
	Escalated                                                 bool
	OpenedAt                                                  time.Time
	Timeline                                                  []struct {
		At       time.Time
		By, What string
	}
}

// IncidentOut is an incident as an agent sees it. Everything in it was written
// by the monitor, a runbook or a staff member, none of it by a customer.
type IncidentOut struct {
	ID        string            `json:"id"`
	Kind      string            `json:"kind"`
	Subject   string            `json:"subject,omitempty"`
	Severity  string            `json:"severity"`
	Status    string            `json:"status"`
	Summary   string            `json:"summary"`
	Signals   map[string]string `json:"signals,omitempty"`
	Escalated bool              `json:"escalated"`
	OpenedAt  time.Time         `json:"openedAt"`
	Timeline  []HistLine        `json:"timeline,omitempty"`
}

func incidentOut(v incidentView, withTimeline bool) IncidentOut {
	o := IncidentOut{ID: v.ID, Kind: v.Kind, Subject: v.Subject, Severity: v.Severity, Status: v.Status, Summary: v.Summary,
		Signals: v.Signals, Escalated: v.Escalated, OpenedAt: v.OpenedAt}
	if withTimeline {
		tl := v.Timeline
		if len(tl) > 20 {
			tl = tl[len(tl)-20:]
		}
		for _, e := range tl {
			w := e.What
			if len(w) > 300 {
				w = w[:300]
			}
			o.Timeline = append(o.Timeline, HistLine{e.At, e.By, w})
		}
	}
	return o
}

type runbookView struct {
	ID, Title string
	AppliesTo []string
	Subjects  []string
	Approvals int
	Steps     []struct {
		Op     string
		Params map[string]string
	}
}

// RunbookOut is one runbook as an agent sees it: what it does, step by step.
type RunbookOut struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	AppliesTo []string `json:"appliesTo"`
	Subjects  []string `json:"onlyForSubjects,omitempty"`
	Approvals int      `json:"peopleWhoMustApprove"`
	Steps     []string `json:"steps"`
}

func fits(rb runbookView, kind, subject string) bool {
	ok := false
	for _, k := range rb.AppliesTo {
		if k == kind {
			ok = true
		}
	}
	if !ok {
		return false
	}
	if len(rb.Subjects) == 0 {
		return true
	}
	for _, s := range rb.Subjects {
		if s == subject {
			return true
		}
	}
	return false
}

// Incidents returns the read tools for incidents and runbooks.
func Incidents(c Console) []Tool {
	return []Tool{
		{
			Name: "list_incidents", Effect: policy.Read,
			Schema:      json.RawMessage(`{"type":"object","properties":{"status":{"type":"string","enum":["OPEN","RESOLVED"]}},"additionalProperties":false}`),
			Description: "List incidents the monitor has opened, optionally only OPEN or RESOLVED ones.",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					Status string `json:"status"`
				}
				if err := decode(args, &in); err != nil {
					return nil, err
				}
				q := url.Values{}
				if in.Status != "" {
					q.Set("status", in.Status)
				}
				var vs []incidentView
				if err := c.Get(ctx, "/api/incidents", q, &vs); err != nil {
					return nil, err
				}
				out := make([]IncidentOut, 0, len(vs))
				for _, v := range vs {
					out = append(out, incidentOut(v, false))
				}
				return out, nil
			},
		},
		{
			Name: "get_incident", Effect: policy.Read, Schema: json.RawMessage(idSchema),
			Description: "Get one incident with its measurements and its timeline (what the monitor saw and what any runbook did).",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					ID string `json:"id"`
				}
				if err := decode(args, &in); err != nil || in.ID == "" {
					return nil, ErrBadArgs
				}
				var v incidentView
				if err := c.Get(ctx, "/api/incidents/"+url.PathEscape(in.ID), nil, &v); err != nil {
					return nil, err
				}
				return incidentOut(v, true), nil
			},
		},
		{
			Name: "list_runbooks", Effect: policy.Read,
			Schema:      json.RawMessage(`{"type":"object","properties":{"incidentId":{"type":"string"}},"additionalProperties":false}`),
			Description: "List the reviewed runbooks with their steps. Give an incident id to see only the ones meant for that incident. You can only suggest running one of these; you cannot change them.",
			Run: func(ctx context.Context, args json.RawMessage) (any, error) {
				var in struct {
					IncidentID string `json:"incidentId"`
				}
				if err := decode(args, &in); err != nil {
					return nil, err
				}
				var rbs []runbookView
				if err := c.Get(ctx, "/api/runbooks", nil, &rbs); err != nil {
					return nil, err
				}
				var kind, subject string
				if in.IncidentID != "" {
					var v incidentView
					if err := c.Get(ctx, "/api/incidents/"+url.PathEscape(in.IncidentID), nil, &v); err != nil {
						return nil, err
					}
					kind, subject = v.Kind, v.Subject
				}
				out := make([]RunbookOut, 0, len(rbs))
				for _, rb := range rbs {
					if in.IncidentID != "" && !fits(rb, kind, subject) {
						continue
					}
					o := RunbookOut{ID: rb.ID, Title: rb.Title, AppliesTo: rb.AppliesTo, Subjects: rb.Subjects, Approvals: rb.Approvals}
					for _, s := range rb.Steps {
						x := s.Op
						if len(s.Params) > 0 {
							var kv []string
							for k, v := range s.Params {
								kv = append(kv, k+"="+v)
							}
							sort.Strings(kv)
							x += "(" + strings.Join(kv, ",") + ")"
						}
						o.Steps = append(o.Steps, x)
					}
					out = append(out, o)
				}
				return out, nil
			},
		},
	}
}
