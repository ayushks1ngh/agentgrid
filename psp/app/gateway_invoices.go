package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/core/static"
)

// GST invoices (ADR-050). A draft becomes an issued invoice with the next
// number of the shop's financial-year series (numbers are given at issue, so
// the series has no gaps), a payment link for its total, and a hosted page and
// PDF the customer can open. Tax is worked out per line in paise: inside the
// supplier's state it is CGST + SGST, across states IGST.

const docInvoice = "invoice"

// InvoiceLine is one row of an invoice, fixed when it is added.
type InvoiceLine struct {
	ProductID string `json:"productId,omitempty"`
	Name      string `json:"name"`
	HSN       string `json:"hsn,omitempty"`
	Qty       int64  `json:"qty"`
	UnitPrice int64  `json:"unitPricePaise"` // before GST
	GSTRate   int    `json:"gstRate"`
	Taxable   int64  `json:"taxablePaise"`
	CGST      int64  `json:"cgstPaise"`
	SGST      int64  `json:"sgstPaise"`
	IGST      int64  `json:"igstPaise"`
	Total     int64  `json:"totalPaise"`
}

// Party is who an invoice is from or to, as it was when the invoice was made.
type Party struct {
	Name    string `json:"name"`
	GSTIN   string `json:"gstin,omitempty"`
	State   string `json:"state,omitempty"`
	Address string `json:"address,omitempty"`
	Email   string `json:"email,omitempty"`
}

// Invoice is a shop's bill to a customer.
type Invoice struct {
	ID         string        `json:"id"`
	MerchantID string        `json:"-"`
	Number     string        `json:"number,omitempty"` // set at issue
	Status     string        `json:"status"`           // DRAFT, ISSUED, PAID, VOID
	CustomerID string        `json:"customerId,omitempty"`
	From       Party         `json:"from"`
	To         Party         `json:"to"`
	Lines      []InvoiceLine `json:"lines"`
	Taxable    int64         `json:"taxablePaise"`
	CGST       int64         `json:"cgstPaise"`
	SGST       int64         `json:"sgstPaise"`
	IGST       int64         `json:"igstPaise"`
	Total      int64         `json:"totalPaise"`
	Notes      string        `json:"notes,omitempty"`
	DueDays    int           `json:"dueDays"`
	CreatedAt  time.Time     `json:"createdAt"`
	IssuedAt   time.Time     `json:"issuedAt,omitempty"`
	DueAt      time.Time     `json:"dueAt,omitempty"`
	LinkID     string        `json:"linkId,omitempty"`
	Reminded   time.Time     `json:"remindedAt,omitempty"`
}

type storedInvoice struct {
	Invoice
	Shop string `json:"shop"`
}

type invoiceLineIn struct {
	ProductID string `json:"productId"`
	Name      string `json:"name"`
	HSN       string `json:"hsn"`
	Qty       int64  `json:"qty"`
	Price     string `json:"price"` // rupees before GST, when there is no productId
	GSTRate   *int   `json:"gstRate"`
}

type invoiceIn struct {
	CustomerID string          `json:"customerId"`
	Lines      []invoiceLineIn `json:"lines"`
	Notes      string          `json:"notes"`
	DueDays    int             `json:"dueDays"`
}

// fyOf is the Indian financial year (April to March) of t, like "2026-27".
func fyOf(t time.Time) string {
	t = t.In(time.FixedZone("IST", 5*3600+1800))
	y := t.Year()
	if t.Month() < time.April {
		y--
	}
	return fmt.Sprintf("%d-%02d", y, (y+1)%100)
}

// taxLine works out a line's tax. Rounding is per line, half up, in paise; the
// two halves of an intra-state tax add up to the whole.
func taxLine(l *InvoiceLine, interState bool) {
	l.Taxable = l.UnitPrice * l.Qty
	tax := (l.Taxable*int64(l.GSTRate) + 50) / 100
	l.CGST, l.SGST, l.IGST = 0, 0, 0
	if interState {
		l.IGST = tax
	} else {
		l.CGST = tax / 2
		l.SGST = tax - l.CGST
	}
	l.Total = l.Taxable + tax
}

// DraftInvoice makes a draft from a customer and lines.
func (a *App) DraftInvoice(m Merchant, in invoiceIn) (Invoice, error) {
	cust, ok := a.customer(m, in.CustomerID)
	if !ok {
		return Invoice{}, fmt.Errorf("%w: choose a customer of this shop", ErrInvalid)
	}
	if len(in.Lines) == 0 || len(in.Lines) > 50 {
		return Invoice{}, fmt.Errorf("%w: an invoice has 1 to 50 lines", ErrInvalid)
	}
	if len(in.Notes) > 300 {
		return Invoice{}, fmt.Errorf("%w: notes are at most 300 characters", ErrInvalid)
	}
	if in.DueDays == 0 {
		in.DueDays = 15
	}
	if in.DueDays < 1 || in.DueDays > 90 {
		return Invoice{}, fmt.Errorf("%w: dueDays is 1 to 90 (the payment link lasts that long)", ErrInvalid)
	}
	set := a.settingsFor(m.ID)
	from := Party{Name: firstNonEmpty(set.LegalName, m.Name), GSTIN: set.GSTIN, State: set.State, Address: set.Address}
	to := Party{Name: cust.Name, GSTIN: cust.GSTIN, State: cust.State, Email: cust.Email}
	inter := from.State != "" && to.State != "" && from.State != to.State
	inv := Invoice{ID: randID("inv_"), MerchantID: m.ID, Status: "DRAFT", CustomerID: cust.ID, From: from, To: to, Notes: strings.TrimSpace(in.Notes), DueDays: in.DueDays, CreatedAt: a.now()}
	for i, li := range in.Lines {
		if li.Qty < 1 || li.Qty > 100000 {
			return Invoice{}, fmt.Errorf("%w: line %d: qty is 1 to 100000", ErrInvalid, i+1)
		}
		l := InvoiceLine{Qty: li.Qty}
		if li.ProductID != "" {
			p, ok := a.product(m, li.ProductID)
			if !ok || !p.Active {
				return Invoice{}, fmt.Errorf("%w: line %d: no such active product", ErrInvalid, i+1)
			}
			l.ProductID, l.Name, l.HSN, l.UnitPrice, l.GSTRate = p.ID, p.Name, p.HSN, p.Price, p.GSTRate
		} else {
			pin := productIn{Name: li.Name, Price: li.Price, HSN: li.HSN, GSTRate: li.GSTRate}
			price, err := pin.check()
			if err != nil {
				return Invoice{}, fmt.Errorf("line %d: %w", i+1, err)
			}
			l.Name, l.HSN, l.UnitPrice, l.GSTRate = pin.Name, pin.HSN, price, 18
			if li.GSTRate != nil {
				l.GSTRate = *li.GSTRate
			}
		}
		taxLine(&l, inter)
		inv.Lines = append(inv.Lines, l)
		inv.Taxable += l.Taxable
		inv.CGST += l.CGST
		inv.SGST += l.SGST
		inv.IGST += l.IGST
		inv.Total += l.Total
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	if err := a.putDoc(docInvoice, inv.ID, storedInvoice{inv, m.ID}); err != nil {
		return Invoice{}, err
	}
	a.invoices[inv.ID] = &inv
	return inv, nil
}

// IssueInvoice gives a draft its number and a payment link. Issuing twice returns the issued invoice.
func (a *App) IssueInvoice(m Merchant, id string) (Invoice, error) {
	a.gmu.Lock()
	inv, ok := a.invoices[id]
	if !ok || inv.MerchantID != m.ID {
		a.gmu.Unlock()
		return Invoice{}, ErrNotFound
	}
	if inv.Status != "DRAFT" {
		cp := *inv
		a.gmu.Unlock()
		return cp, nil
	}
	now := a.now()
	fy := fyOf(now)
	set := ShopSettings{MerchantID: m.ID}
	if s, ok := a.shopSettings[m.ID]; ok {
		set = *s
	}
	if set.InvoiceSeq == nil {
		set.InvoiceSeq = map[string]int{}
	}
	set.InvoiceSeq[fy]++
	number := fmt.Sprintf("%s/%s/%04d", firstNonEmpty(set.InvoicePrefix, "INV"), fy, set.InvoiceSeq[fy])
	if err := a.putDoc(docSettings, m.ID, &set); err != nil {
		a.gmu.Unlock()
		return Invoice{}, err
	}
	a.shopSettings[m.ID] = &set
	total, due := inv.Total, inv.DueDays
	a.gmu.Unlock()

	// The link is made with the number as its id, so issuing again cannot make a second one.
	lv, err := a.CreateLink(m, LinkInput{LinkID: strings.ReplaceAll(number, "/", "-"), Amount: rupees(total), Note: "Invoice " + number, TTL: int32(due * 24 * 3600)})
	if err != nil {
		return Invoice{}, fmt.Errorf("could not make the payment link: %w", err)
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	inv.Number, inv.Status, inv.IssuedAt, inv.DueAt, inv.LinkID = number, "ISSUED", now, now.Add(time.Duration(due)*24*time.Hour), lv["id"].(string)
	if err := a.putDoc(docInvoice, inv.ID, storedInvoice{*inv, m.ID}); err != nil {
		return Invoice{}, err
	}
	return *inv, nil
}

// VoidInvoice cancels an unpaid invoice; its number stays used (the series keeps no gaps) and its link stops.
func (a *App) VoidInvoice(m Merchant, id string) (Invoice, error) {
	inv, err := a.invoiceView(m, id)
	if err != nil {
		return Invoice{}, err
	}
	if inv.Status == "PAID" {
		return inv, fmt.Errorf("%w: a paid invoice is not voided; refund the payment instead", ErrConflict)
	}
	if inv.LinkID != "" {
		_ = a.CancelLink(m, inv.LinkID)
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	cur := a.invoices[id]
	cur.Status = "VOID"
	if err := a.putDoc(docInvoice, cur.ID, storedInvoice{*cur, m.ID}); err != nil {
		return Invoice{}, err
	}
	return *cur, nil
}

// invoiceView returns an invoice with its status brought up to date from its link.
func (a *App) invoiceView(m Merchant, id string) (Invoice, error) {
	a.gmu.Lock()
	inv, ok := a.invoices[id]
	if !ok || (m.ID != "" && inv.MerchantID != m.ID) {
		a.gmu.Unlock()
		return Invoice{}, ErrNotFound
	}
	cp := *inv
	a.gmu.Unlock()
	if cp.Status == "ISSUED" && cp.LinkID != "" && a.linkPaid(cp.LinkID) {
		a.gmu.Lock()
		inv.Status = "PAID"
		_ = a.putDoc(docInvoice, inv.ID, storedInvoice{*inv, inv.MerchantID})
		cp = *inv
		a.gmu.Unlock()
	}
	return cp, nil
}

// linkPaid says whether the link's latest order is paid.
func (a *App) linkPaid(id string) bool {
	a.gmu.Lock()
	l, ok := a.links[id]
	var last string
	if ok && len(l.Orders) > 0 {
		last = l.Orders[len(l.Orders)-1]
	}
	a.gmu.Unlock()
	if last == "" {
		return false
	}
	o, ok := a.GetOrder(last)
	return ok && o.Status == "PAID"
}

// Invoices lists a shop's invoices, newest first.
func (a *App) Invoices(m Merchant) []Invoice {
	a.gmu.Lock()
	var ids []string
	for id, inv := range a.invoices {
		if inv.MerchantID == m.ID {
			ids = append(ids, id)
		}
	}
	a.gmu.Unlock()
	out := []Invoice{}
	for _, id := range ids {
		if v, err := a.invoiceView(m, id); err == nil {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func (a *App) invoicePayURL(inv Invoice) string {
	if inv.LinkID == "" || inv.Status != "ISSUED" {
		return ""
	}
	return a.publicBase(inv.MerchantID) + "/pay/" + inv.LinkID
}

func (a *App) invoicePageURL(inv Invoice) string {
	return a.publicBase(inv.MerchantID) + "/invoice/" + inv.ID
}

// RemindInvoice emails the customer the invoice page (when mail is on and the customer has an
// email) and always returns the link and a WhatsApp share link. At most one email an hour.
func (a *App) RemindInvoice(ctx context.Context, m Merchant, id string) (map[string]any, error) {
	inv, err := a.invoiceView(m, id)
	if err != nil {
		return nil, err
	}
	if inv.Status != "ISSUED" {
		return nil, fmt.Errorf("%w: only an issued, unpaid invoice is reminded", ErrConflict)
	}
	page := a.invoicePageURL(inv)
	text := fmt.Sprintf("%s: invoice %s for %s is due %s. View and pay: %s", inv.From.Name, inv.Number, rupeeText(inv.Total), inv.DueAt.Format("2 Jan 2006"), page)
	out := map[string]any{"page": page, "whatsapp": "https://wa.me/?text=" + url.QueryEscape(text), "mailed": false}
	mailer := a.cfg.Gateway.Mailer
	if mailer == nil || inv.To.Email == "" {
		return out, nil
	}
	a.gmu.Lock()
	cur := a.invoices[id]
	if a.now().Sub(cur.Reminded) < time.Hour {
		a.gmu.Unlock()
		out["note"] = "An email was sent within the last hour."
		return out, nil
	}
	cur.Reminded = a.now()
	_ = a.putDoc(docInvoice, cur.ID, storedInvoice{*cur, cur.MerchantID})
	a.gmu.Unlock()
	if err := mailer.Send(ctx, inv.To.Email, "Invoice "+inv.Number+" from "+inv.From.Name, text+"\n"); err == nil {
		out["mailed"] = true
	}
	return out, nil
}

func rupeeText(p int64) string { return "Rs. " + rupees(p) }

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// publicInvoice is what the customer's invoice page may show.
func (a *App) publicInvoice(inv Invoice) map[string]any {
	var br *brand
	if m, ok := a.merchant(inv.MerchantID); ok {
		br = brandOf(m) // the shop's look on its invoice page (ADR-066)
	}
	return map[string]any{"brand": br, "number": inv.Number, "status": inv.Status, "from": inv.From, "to": Party{Name: inv.To.Name, GSTIN: inv.To.GSTIN, State: inv.To.State},
		"lines": inv.Lines, "taxablePaise": inv.Taxable, "cgstPaise": inv.CGST, "sgstPaise": inv.SGST, "igstPaise": inv.IGST, "totalPaise": inv.Total,
		"notes": inv.Notes, "issuedAt": inv.IssuedAt, "dueAt": inv.DueAt, "payUrl": a.invoicePayURL(inv)}
}

// InvoicePDF draws the invoice.
func InvoicePDF(inv Invoice) []byte {
	var l []pdfLine
	y := 800.0
	put := func(x float64, size float64, bold bool, s string) {
		l = append(l, pdfLine{x: x, y: y, size: size, bold: bold, text: s})
	}
	right := func(x float64, size float64, bold bool, s string) {
		l = append(l, pdfLine{x: x, y: y, size: size, bold: bold, text: s, right: true})
	}
	title := "TAX INVOICE"
	if inv.From.GSTIN == "" {
		title = "INVOICE"
	}
	put(40, 18, true, title)
	right(555, 10, false, "No. "+firstNonEmpty(inv.Number, "DRAFT"))
	y -= 14
	right(555, 10, false, "Date "+inv.IssuedAt.Format("02 Jan 2006"))
	y -= 14
	if !inv.DueAt.IsZero() {
		right(555, 10, false, "Due "+inv.DueAt.Format("02 Jan 2006"))
	}
	y -= 26
	put(40, 9, true, "FROM")
	put(300, 9, true, "BILL TO")
	y -= 14
	put(40, 11, true, inv.From.Name)
	put(300, 11, true, inv.To.Name)
	for _, row := range [][2]string{{inv.From.Address, ""}, {gstLine(inv.From), gstLine(inv.To)}, {stateLine(inv.From), stateLine(inv.To)}} {
		y -= 13
		put(40, 9, false, row[0])
		put(300, 9, false, row[1])
	}
	y -= 24
	cols := []struct {
		x     float64
		right bool
		h     string
	}{{40, false, "Item"}, {250, false, "HSN/SAC"}, {320, true, "Qty"}, {390, true, "Rate"}, {430, true, "GST"}, {555, true, "Amount"}}
	for _, c := range cols {
		if c.right {
			right(c.x, 9, true, c.h)
		} else {
			put(c.x, 9, true, c.h)
		}
	}
	y -= 6
	l = append(l, pdfLine{x: 40, x2: 555, y: y, rule: true})
	for _, li := range inv.Lines {
		y -= 15
		name := li.Name
		if len(name) > 38 {
			name = name[:38] + "..."
		}
		put(40, 9, false, name)
		put(250, 9, false, li.HSN)
		right(320, 9, false, fmt.Sprint(li.Qty))
		right(390, 9, false, rupees(li.UnitPrice))
		right(430, 9, false, fmt.Sprintf("%d%%", li.GSTRate))
		right(555, 9, false, rupees(li.Taxable))
	}
	y -= 8
	l = append(l, pdfLine{x: 40, x2: 555, y: y, rule: true})
	sum := func(label string, p int64, bold bool) {
		y -= 15
		right(450, 9, bold, label)
		right(555, 9, bold, "Rs. "+rupees(p))
	}
	sum("Taxable value", inv.Taxable, false)
	if inv.IGST > 0 {
		sum("IGST", inv.IGST, false)
	} else {
		sum("CGST", inv.CGST, false)
		sum("SGST", inv.SGST, false)
	}
	sum("Total", inv.Total, true)
	if inv.Notes != "" {
		y -= 28
		put(40, 9, false, inv.Notes)
	}
	y -= 30
	put(40, 8, false, "Status: "+inv.Status+". Made on Agentgrid, a demo network: no real money moves.")
	return (&pdfDoc{pages: [][]pdfLine{l}}).bytes()
}

func gstLine(p Party) string {
	if p.GSTIN == "" {
		return ""
	}
	return "GSTIN " + p.GSTIN
}

func stateLine(p Party) string {
	if p.State == "" {
		return ""
	}
	return "State code " + p.State
}

func (a *App) loadInvoiceDocsLocked(ctx context.Context, d DocStore) error {
	if err := a.loadSubDocsLocked(ctx, d); err != nil {
		return err
	}
	docs, err := d.LoadDocs(ctx, docInvoice)
	if err != nil {
		return err
	}
	for _, raw := range docs {
		var s storedInvoice
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("a stored invoice cannot be read: %w", err)
		}
		inv := s.Invoice
		inv.MerchantID = s.Shop
		a.invoices[inv.ID] = &inv
	}
	return nil
}

func (a *App) invoiceRoutes(mux *http.ServeMux, sub *static.Files, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	one := func(w http.ResponseWriter, r *http.Request, f func(Merchant, string) (Invoice, error)) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		inv, err := f(m, r.PathValue("id"))
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, a.invoiceJSON(inv))
	}
	mux.HandleFunc("POST /gw/v1/invoices", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in invoiceIn
		if !readBody(w, r, &in) {
			return
		}
		inv, err := a.DraftInvoice(m, in)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, a.invoiceJSON(inv))
	})
	mux.HandleFunc("GET /gw/v1/invoices", func(w http.ResponseWriter, r *http.Request) {
		if m, ok := auth(w, r); ok {
			list := []map[string]any{}
			for _, inv := range a.Invoices(m) {
				list = append(list, a.invoiceJSON(inv))
			}
			writeJSON(w, 200, map[string]any{"invoices": list})
		}
	})
	mux.HandleFunc("GET /gw/v1/invoices/{id}", func(w http.ResponseWriter, r *http.Request) { one(w, r, a.invoiceView) })
	mux.HandleFunc("POST /gw/v1/invoices/{id}/issue", func(w http.ResponseWriter, r *http.Request) { one(w, r, a.IssueInvoice) })
	mux.HandleFunc("POST /gw/v1/invoices/{id}/void", func(w http.ResponseWriter, r *http.Request) { one(w, r, a.VoidInvoice) })
	mux.HandleFunc("POST /gw/v1/invoices/{id}/remind", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		out, err := a.RemindInvoice(r.Context(), m, r.PathValue("id"))
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, out)
	})
	pdf := func(w http.ResponseWriter, inv Invoice) {
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", `inline; filename="`+strings.ReplaceAll(firstNonEmpty(inv.Number, inv.ID), "/", "-")+`.pdf"`)
		w.Header().Set("Cache-Control", "no-store")
		w.Write(InvoicePDF(inv))
	}
	mux.HandleFunc("GET /gw/v1/invoices/{id}/pdf", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		inv, err := a.invoiceView(m, r.PathValue("id"))
		if err != nil {
			gwErr(w, err)
			return
		}
		pdf(w, inv)
	})
	// The customer's view: only an issued, paid or void invoice, by its unguessable id.
	public := func(w http.ResponseWriter, r *http.Request) (Invoice, bool) {
		inv, err := a.invoiceView(Merchant{}, r.PathValue("id"))
		if err != nil || inv.Status == "DRAFT" {
			writeJSON(w, 404, map[string]string{"error": "invoice not found"})
			return Invoice{}, false
		}
		return inv, true
	}
	mux.HandleFunc("GET /gw/v1/public/invoices/{id}", func(w http.ResponseWriter, r *http.Request) {
		if inv, ok := public(w, r); ok {
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, 200, a.publicInvoice(inv))
		}
	})
	mux.HandleFunc("GET /gw/v1/public/invoices/{id}/pdf", func(w http.ResponseWriter, r *http.Request) {
		if inv, ok := public(w, r); ok {
			pdf(w, inv)
		}
	})
	mux.HandleFunc("GET /invoice/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Referrer-Policy", "no-referrer")
		sub.Serve(w, r, "invoice.html")
	})
}

func (a *App) invoiceJSON(inv Invoice) map[string]any {
	b, _ := json.Marshal(inv)
	var v map[string]any
	_ = json.Unmarshal(b, &v)
	v["page"] = a.invoicePageURL(inv)
	v["payUrl"] = a.invoicePayURL(inv)
	return v
}
