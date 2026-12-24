package app

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Going live (ADR-101). A shop made at sign-up is a sandbox shop (ADR-096). Its owner asks to go
// live by sending the business's details and the bank account its money settles to; an operator
// checks them and approves, asks for changes, or refuses. Approval takes the shop out of the
// sandbox: live keys and live mode open. Real money still needs the licensed partner (P7.4); on
// the demo network a live shop's payments go through the demo banks like every other shop's.
//
// Only a person signed in to the console as the shop's owner or an admin can send the form; no API
// key can. The operator sees the PAN, GSTIN and IFSC in full, the account number masked but for
// its last four digits; the shop sees what it sent the same way.

const docActivation = "activation"

var (
	panRE       = regexp.MustCompile(`^[A-Z]{5}[0-9]{4}[A-Z]$`)
	ifscRE      = regexp.MustCompile(`^[A-Z]{4}0[A-Z0-9]{6}$`)
	acctRE      = regexp.MustCompile(`^[0-9]{9,18}$`)
	pinRE       = regexp.MustCompile(`^[1-9][0-9]{5}$`)
	shopPhoneRE = regexp.MustCompile(`^\+?[0-9]{10,13}$`)
)

var businessTypes = map[string]bool{"individual": true, "proprietorship": true, "partnership": true, "llp": true,
	"private_limited": true, "public_limited": true, "trust": true, "society": true}

// Activation is a shop's request to go live.
type Activation struct {
	ShopID       string    `json:"shopId"`
	State        string    `json:"state"` // draft, submitted, changes_requested, approved, rejected
	LegalName    string    `json:"legalName"`
	BusinessType string    `json:"businessType"`
	PAN          string    `json:"pan"`
	GSTIN        string    `json:"gstin,omitempty"`
	Address      string    `json:"address"`
	City         string    `json:"city"`
	StateName    string    `json:"stateName"`
	PIN          string    `json:"pinCode"`
	Website      string    `json:"website,omitempty"`
	Sells        string    `json:"sells"` // what the business sells, in its own words
	Phone        string    `json:"phone"`
	Holder       string    `json:"accountHolder"`
	Account      string    `json:"accountNumber"`
	IFSC         string    `json:"ifsc"`
	By           string    `json:"submittedBy,omitempty"`
	SubmittedAt  time.Time `json:"submittedAt,omitempty"`
	DecidedBy    string    `json:"decidedBy,omitempty"`
	DecidedAt    time.Time `json:"decidedAt,omitempty"`
	Note         string    `json:"note,omitempty"` // the operator's reason, shown to the shop
	Updated      time.Time `json:"updated"`
}

// view is what a screen shows: the account number masked but for its last four digits.
func (x Activation) view() Activation {
	if n := len(x.Account); n > 4 {
		x.Account = strings.Repeat("•", n-4) + x.Account[n-4:]
	}
	return x
}

func clean(s string, max int) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s))
	if len([]rune(s)) > max {
		s = string([]rune(s)[:max])
	}
	return s
}

// check normalises the form and says what is missing or wrong, field by field.
func (x *Activation) check() error {
	up := func(s string) string { return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), " ", "")) }
	x.LegalName, x.Address, x.City, x.StateName = clean(x.LegalName, 120), clean(x.Address, 200), clean(x.City, 60), clean(x.StateName, 60)
	x.Website, x.Sells, x.Holder = clean(x.Website, 200), clean(x.Sells, 300), clean(x.Holder, 120)
	x.PAN, x.GSTIN, x.IFSC = up(x.PAN), up(x.GSTIN), up(x.IFSC)
	x.Account, x.PIN, x.Phone = strings.ReplaceAll(strings.TrimSpace(x.Account), " ", ""), strings.TrimSpace(x.PIN), strings.ReplaceAll(strings.TrimSpace(x.Phone), " ", "")
	var bad []string
	need := func(ok bool, msg string) {
		if !ok {
			bad = append(bad, msg)
		}
	}
	need(x.LegalName != "", "the business's legal name")
	need(businessTypes[x.BusinessType], "the kind of business")
	need(panRE.MatchString(x.PAN), "a PAN like ABCDE1234F")
	need(x.GSTIN == "" || (gstinRE.MatchString(x.GSTIN) && x.GSTIN[2:12] == x.PAN), "a GSTIN that carries the same PAN, or none")
	need(x.Address != "" && x.City != "" && x.StateName != "", "the registered address, city and state")
	need(pinRE.MatchString(x.PIN), "a 6-digit PIN code")
	need(x.Sells != "", "what the business sells")
	need(shopPhoneRE.MatchString(x.Phone), "a phone number of 10 to 13 digits")
	need(x.Holder != "", "the bank account holder's name")
	need(acctRE.MatchString(x.Account), "an account number of 9 to 18 digits")
	need(ifscRE.MatchString(x.IFSC), "an IFSC like HDFC0001234")
	if len(bad) > 0 {
		return fmt.Errorf("%w: please give %s", ErrInvalid, strings.Join(bad, "; "))
	}
	return nil
}

func (a *App) activationOf(shopID string) (Activation, bool) {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	x, ok := a.activations[shopID]
	if !ok {
		return Activation{}, false
	}
	return *x, true
}

// SaveActivation stores the shop's form, and sends it for review when submit is set. A form under
// review or decided cannot be changed; one sent back for changes can.
func (a *App) SaveActivation(m Merchant, by string, in Activation, submit bool) (Activation, error) {
	if !m.Sandbox {
		return Activation{}, fmt.Errorf("%w: this shop is already live", ErrInvalid)
	}
	in.ShopID = m.ID
	if old, ok := a.activationOf(m.ID); ok {
		switch old.State {
		case "submitted":
			return Activation{}, fmt.Errorf("%w: the request is with the operator; wait for their answer", ErrInvalid)
		case "approved", "rejected":
			return Activation{}, fmt.Errorf("%w: the request was already %s", ErrInvalid, old.State)
		}
		if strings.Trim(in.Account, "•") != in.Account || in.Account == "" { // the masked number came back unchanged
			in.Account = old.Account
		}
		in.Note = old.Note
	}
	if submit {
		if err := in.check(); err != nil {
			return Activation{}, err
		}
		in.State, in.By, in.SubmittedAt = "submitted", by, a.now()
	} else {
		_ = in.check() // tidy what is there; a draft may be incomplete
		in.State = "draft"
	}
	in.DecidedBy, in.DecidedAt = "", time.Time{}
	in.Updated = a.now()
	if err := a.putDoc(docActivation, m.ID, in); err != nil {
		return Activation{}, err
	}
	a.gmu.Lock()
	if a.activations == nil {
		a.activations = map[string]*Activation{}
	}
	cp := in
	a.activations[m.ID] = &cp
	a.gmu.Unlock()
	return in.view(), nil
}

// DecideActivation is the operator's answer: approve, changes (send back with a note) or reject.
func (a *App) DecideActivation(shopID, decision, note, by string) (Activation, error) {
	x, ok := a.activationOf(shopID)
	if !ok || x.State != "submitted" {
		return Activation{}, fmt.Errorf("%w: no request from this shop is waiting", ErrInvalid)
	}
	note = clean(note, 500)
	switch decision {
	case "approve":
		x.State = "approved"
	case "changes":
		if note == "" {
			return Activation{}, fmt.Errorf("%w: say what the shop should change", ErrInvalid)
		}
		x.State = "changes_requested"
	case "reject":
		if note == "" {
			return Activation{}, fmt.Errorf("%w: give the shop a reason", ErrInvalid)
		}
		x.State = "rejected"
	default:
		return Activation{}, fmt.Errorf("%w: decision is approve, changes or reject", ErrInvalid)
	}
	x.Note, x.DecidedBy, x.DecidedAt, x.Updated = note, clean(by, 120), a.now(), a.now()
	if x.State == "approved" {
		if err := a.goLive(shopID); err != nil {
			return Activation{}, err
		}
	}
	if err := a.putDoc(docActivation, shopID, x); err != nil {
		return Activation{}, err
	}
	a.gmu.Lock()
	cp := x
	a.activations[shopID] = &cp
	a.gmu.Unlock()
	return x.view(), nil
}

// goLive takes a self-serve shop out of the sandbox.
func (a *App) goLive(id string) error {
	a.shops.mu.Lock()
	defer a.shops.mu.Unlock()
	m, ok := a.shops.m[id]
	if !ok {
		return fmt.Errorf("%w: only a shop made at sign-up goes live this way", ErrInvalid)
	}
	m.Sandbox = false
	if err := a.putDoc(docShop, id, m); err != nil {
		return err
	}
	a.shops.m[id] = m
	return nil
}

// Activations lists the requests for the operator, waiting ones first, then newest.
func (a *App) Activations() []Activation {
	a.gmu.Lock()
	out := make([]Activation, 0, len(a.activations))
	for _, x := range a.activations {
		if x.State != "draft" {
			out = append(out, x.view())
		}
	}
	a.gmu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if (out[i].State == "submitted") != (out[j].State == "submitted") {
			return out[i].State == "submitted"
		}
		return out[i].Updated.After(out[j].Updated)
	})
	return out
}

func (a *App) loadActivationDocs(ctx context.Context, d DocStore) error {
	raw, err := d.LoadDocs(ctx, docActivation)
	if err != nil {
		return err
	}
	a.activations = map[string]*Activation{}
	for _, b := range raw {
		var x Activation
		if err := json.Unmarshal(b, &x); err != nil {
			return fmt.Errorf("a stored activation cannot be read: %w", err)
		}
		a.activations[x.ShopID] = &x
	}
	return nil
}

func (a *App) activationRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/activation", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		x, found := a.activationOf(m.ID)
		if !found {
			state := "none"
			if !m.Sandbox {
				state = "live"
			}
			writeJSON(w, 200, map[string]any{"state": state, "sandbox": m.Sandbox})
			return
		}
		writeJSON(w, 200, map[string]any{"state": x.State, "sandbox": m.Sandbox, "activation": x.view()})
	})
	mux.HandleFunc("POST /gw/v1/activation", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		sess, ok := a.person(r)
		if !ok {
			writeJSON(w, 403, map[string]string{"error": "The shop's owner or an admin sends this, signed in to the console; a key cannot."})
			return
		}
		var in struct {
			Activation
			Submit bool `json:"submit"`
		}
		if !readBody(w, r, &in) {
			return
		}
		x, err := a.SaveActivation(m, sess.Email, in.Activation, in.Submit)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"state": x.State, "sandbox": true, "activation": x})
	})
}

// opsActivationRoutes are the operator's: list the requests, and decide one.
func (a *App) opsActivationRoutes(mux *http.ServeMux, tok string) {
	okTok := func(w http.ResponseWriter, r *http.Request) bool {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
			writeJSON(w, 401, map[string]string{"error": "missing or wrong operator token"})
			return false
		}
		w.Header().Set("Cache-Control", "no-store")
		return true
	}
	mux.HandleFunc("GET /gw/ops/activations", func(w http.ResponseWriter, r *http.Request) {
		if okTok(w, r) {
			writeJSON(w, 200, map[string]any{"activations": a.Activations()})
		}
	})
	mux.HandleFunc("POST /gw/ops/activations/{shop}/decide", func(w http.ResponseWriter, r *http.Request) {
		if !okTok(w, r) {
			return
		}
		var in struct{ Decision, Note, By string }
		if !readBody(w, r, &in) {
			return
		}
		x, err := a.DecideActivation(r.PathValue("shop"), in.Decision, in.Note, in.By)
		if err != nil {
			if errors.Is(err, ErrInvalid) {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, x)
	})
}
