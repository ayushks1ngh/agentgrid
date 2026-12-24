package app

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// An invoice drafted from a message (ADR-074). A shop pastes what a customer wrote ("Hi, it's
// Asha Traders, please send 2 cotton tees and 1 kurta @ 899, due in 15 days") and gets a
// proposal: the customer it matched (or a new one to add), the lines it read, matched to the
// catalogue, and what it could not read. Nothing is saved: a person reviews it, saves it as a
// draft invoice, and issues it as usual. The text is data; nothing in it is followed.

// InvoiceProposal is what was read from a message.
type InvoiceProposal struct {
	CustomerID  string         `json:"customerId,omitempty"`
	Customer    string         `json:"customer,omitempty"` // the matched customer's name
	NewCustomer *Customer      `json:"newCustomer,omitempty"`
	Lines       []proposalLine `json:"lines"`
	DueDays     int            `json:"dueDays,omitempty"`
	Unread      []string       `json:"unread,omitempty"`    // parts of the message that looked like items but did not parse
	Questions   []string       `json:"questions,omitempty"` // what a person should check
}

type proposalLine struct {
	ProductID string `json:"productId,omitempty"`
	Name      string `json:"name"`
	Qty       int64  `json:"qty"`
	Price     string `json:"price,omitempty"` // rupees before GST, when not from the catalogue
	GSTRate   *int   `json:"gstRate,omitempty"`
}

var (
	emailInText = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	phoneInText = regexp.MustCompile(`(?:\+91[\s-]?)?\b[6-9]\d{4}[\s-]?\d{5}\b`)
	gstinInText = regexp.MustCompile(`\b\d{2}[A-Z]{5}\d{4}[A-Z][1-9A-Z]Z[0-9A-Z]\b`)
	dueInText   = regexp.MustCompile(`(?i)\b(?:due\s+(?:in|within)|within|net|in)\s+(\d{1,3})\s*days?\b`)
	nameInText  = regexp.MustCompile(`\b(?i:this is|it'?s|from|for|bill(?:\s+to)?|customer:?)\s+([A-Z][\w&'-]*(?:\s+[A-Z][\w&'-]*){0,4})`) // a name stops at a sentence's end
	// "2 x cotton tee @ 499", "2 cotton tees at ₹499", "3 kurta", "kurta x2 899"
	itemQtyFirst = regexp.MustCompile(`(?i)^(\d{1,4})\s*(?:x|×|nos?\.?|pcs?\.?|pieces?|units?)?\s+([a-z][a-z0-9 &'/-]{1,60}?)(?:\s*(?:@|at|for|each|for each|-|:)\s*(?:₹|rs\.?|inr)?\s*([\d,]+(?:\.\d{1,2})?)(?:\s*(?:each|/-|per\s+\w+))?)?$`)
	itemQtyAfter = regexp.MustCompile(`(?i)^([a-z][a-z0-9 &'/-]{1,60}?)\s*(?:x|×|qty:?)\s*(\d{1,4})(?:\s*(?:@|at|for|-|:)?\s*(?:₹|rs\.?|inr)?\s*([\d,]+(?:\.\d{1,2})?))?$`)
	splitItems   = regexp.MustCompile(`(?i)\s*(?:\n|;|,|[.!?](?:\s+|$)|\band\b|\bplus\b|\balso\b)\s*`)
	thousands    = regexp.MustCompile(`(\d),(\d{2,3})\b`) // 1,250 and 1,25,000 are one number
	leadWords    = regexp.MustCompile(`(?i)^(?:hi|hello|hey|dear|sir|madam|please|pls|kindly|send|bill|invoice|me|us|for|from|need|want|order|i'?d like|can you|could you)[\s,!:.]+`)
)

func normName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimSuffix(s, "es")
	s = strings.TrimSuffix(s, "s")
	return s
}

// ProposeInvoice reads a message into an invoice proposal for shop m. It saves nothing.
func (a *App) ProposeInvoice(m Merchant, text string) (InvoiceProposal, error) {
	text = strings.TrimSpace(text)
	if text == "" || len(text) > 2000 {
		return InvoiceProposal{}, fmt.Errorf("%w: paste a message of up to 2000 characters", ErrInvalid)
	}
	p := InvoiceProposal{Lines: []proposalLine{}}
	a.gmu.Lock()
	var customers []Customer
	for _, c := range a.customers {
		if c.MerchantID == m.ID {
			customers = append(customers, *c)
		}
	}
	var products []Product
	for _, x := range a.products {
		if x.MerchantID == m.ID && x.Active {
			products = append(products, *x)
		}
	}
	a.gmu.Unlock()

	// The customer: by email, phone or GSTIN first, then by name.
	email, phone, gstin := emailInText.FindString(text), phoneInText.FindString(text), gstinInText.FindString(text)
	digits := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, s)
	}
	name := ""
	if mm := nameInText.FindStringSubmatch(text); mm != nil {
		name = strings.TrimRight(mm[1], ".,!")
	}
	for _, c := range customers {
		switch {
		case email != "" && strings.EqualFold(c.Email, email),
			phone != "" && c.Phone != "" && strings.HasSuffix(digits(c.Phone), digits(phone)[max(0, len(digits(phone))-10):]),
			gstin != "" && c.GSTIN == gstin,
			name != "" && strings.EqualFold(c.Name, name):
			p.CustomerID, p.Customer = c.ID, c.Name
		}
		if p.CustomerID != "" {
			break
		}
	}
	if p.CustomerID == "" {
		if name != "" || email != "" || phone != "" {
			p.NewCustomer = &Customer{Name: name, Email: email, Phone: strings.ReplaceAll(phone, " ", ""), GSTIN: gstin}
			if name == "" {
				p.NewCustomer.Name = "New customer"
				p.Questions = append(p.Questions, "What is the customer's name?")
			}
			p.Questions = append(p.Questions, "This customer is new; check the details before saving.")
		} else {
			p.Questions = append(p.Questions, "Who is the invoice for? No customer was found in the message.")
		}
	}
	if mm := dueInText.FindStringSubmatch(text); mm != nil {
		p.DueDays, _ = strconv.Atoi(mm[1])
		if p.DueDays < 1 || p.DueDays > 365 {
			p.DueDays = 0
		}
	}

	// The items: each part of the message that starts or ends with a quantity.
	clean := emailInText.ReplaceAllString(text, " ")
	clean = phoneInText.ReplaceAllString(clean, " ")
	clean = gstinInText.ReplaceAllString(clean, " ")
	clean = dueInText.ReplaceAllString(clean, " ")
	clean = nameInText.ReplaceAllString(clean, " ; ") // "For Asha Traders: 4 tees" leaves the tees
	for thousands.MatchString(clean) {
		clean = thousands.ReplaceAllString(clean, "$1$2")
	}
	for _, part := range splitItems.Split(clean, -1) {
		part = strings.TrimSpace(strings.Trim(strings.TrimSpace(part), ".!?:-"))
		for leadWords.MatchString(part) {
			part = leadWords.ReplaceAllString(part, "")
		}
		if part == "" {
			continue
		}
		var qty int64
		var item, price string
		if mm := itemQtyFirst.FindStringSubmatch(part); mm != nil {
			qty, _ = strconv.ParseInt(mm[1], 10, 64)
			item, price = mm[2], mm[3]
		} else if mm := itemQtyAfter.FindStringSubmatch(part); mm != nil {
			qty, _ = strconv.ParseInt(mm[2], 10, 64)
			item, price = mm[1], mm[3]
		} else {
			if strings.ContainsAny(part, "0123456789") && !nameInText.MatchString(part) {
				p.Unread = append(p.Unread, part)
			}
			continue
		}
		if qty <= 0 || qty > 10000 {
			p.Unread = append(p.Unread, part)
			continue
		}
		item = strings.TrimSpace(item)
		line := proposalLine{Name: item, Qty: qty}
		want := normName(item)
		for _, x := range products {
			n := normName(x.Name)
			if n == want || strings.Contains(n, want) && len(want) >= 4 || strings.Contains(want, n) && len(n) >= 4 {
				line.ProductID, line.Name = x.ID, x.Name
				break
			}
		}
		price = strings.ReplaceAll(price, ",", "")
		switch {
		case line.ProductID != "" && price != "":
			line.ProductID = "" // the message names its own price: keep the name, use that price, ask
			line.Price = price
			p.Questions = append(p.Questions, fmt.Sprintf("%s: the message says %s, not the catalogue price.", item, price))
		case line.ProductID == "" && price != "":
			line.Price = price
		case line.ProductID == "":
			p.Questions = append(p.Questions, fmt.Sprintf("%s is not in your catalogue and has no price.", item))
		}
		if line.ProductID == "" {
			if _, err := ParseAmount(nz(line.Price)); err != nil && line.Price != "" {
				p.Unread = append(p.Unread, part)
				continue
			}
		}
		p.Lines = append(p.Lines, line)
	}
	if len(p.Lines) == 0 {
		p.Questions = append(p.Questions, "No items were found. Add them by hand.")
	}
	if len(p.Lines) > 50 {
		p.Lines = p.Lines[:50]
	}
	return p, nil
}

func nz(s string) string {
	if s == "" {
		return "0"
	}
	return s
}

func (a *App) invoiceTextRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("POST /gw/v1/invoices/propose", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in struct {
			Text string `json:"text"`
		}
		if !readBody(w, r, &in) {
			return
		}
		p, err := a.ProposeInvoice(m, in.Text)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"proposal": p, "note": "Nothing was saved. Check it, then save it as a draft invoice."})
	})
}
