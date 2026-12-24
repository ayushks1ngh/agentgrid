package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/mail"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ayushks1ngh/npci/core/upiqr"
)

// Customers and a product catalogue (ADR-049), per shop. They are the shop's
// records for invoices and subscriptions; nothing here moves money. Products
// carry a GST rate and HSN/SAC code so an invoice can show tax correctly.

const (
	docCustomer = "customer"
	docProduct  = "product"
)

// Customer is someone a shop bills.
type Customer struct {
	ID         string            `json:"id"`
	MerchantID string            `json:"-"`
	Name       string            `json:"name"`
	Email      string            `json:"email,omitempty"`
	Phone      string            `json:"phone,omitempty"`
	VPA        string            `json:"vpa,omitempty"`
	GSTIN      string            `json:"gstin,omitempty"`
	State      string            `json:"state,omitempty"` // two-digit GST state code, for place of supply
	Metadata   map[string]string `json:"metadata,omitempty"`
	CreatedAt  time.Time         `json:"createdAt"`
	UpdatedAt  time.Time         `json:"updatedAt"`
}

// Product is something a shop sells, at a price before tax.
type Product struct {
	ID         string    `json:"id"`
	MerchantID string    `json:"-"`
	Name       string    `json:"name"`
	Desc       string    `json:"description,omitempty"`
	Price      int64     `json:"pricePaise"` // before GST
	Unit       string    `json:"unit,omitempty"`
	GSTRate    int       `json:"gstRate"`       // percent: 0, 5, 12, 18 or 28
	HSN        string    `json:"hsn,omitempty"` // HSN (goods) or SAC (services) code
	Active     bool      `json:"active"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

var (
	gstinRE = regexp.MustCompile(`^[0-3][0-9][A-Z]{5}[0-9]{4}[A-Z][1-9A-Z]Z[0-9A-Z]$`)
	hsnRE   = regexp.MustCompile(`^[0-9]{4,8}$`)
	stateRE = regexp.MustCompile(`^[0-3][0-9]$`)
	gstRate = map[int]bool{0: true, 5: true, 12: true, 18: true, 28: true}
)

type customerIn struct {
	Name     string            `json:"name"`
	Email    string            `json:"email"`
	Phone    string            `json:"phone"`
	VPA      string            `json:"vpa"`
	GSTIN    string            `json:"gstin"`
	State    string            `json:"state"`
	Metadata map[string]string `json:"metadata"`
}

func (in *customerIn) check() error {
	in.Name, in.Email, in.Phone = strings.TrimSpace(in.Name), strings.ToLower(strings.TrimSpace(in.Email)), strings.TrimSpace(in.Phone)
	in.VPA, in.GSTIN, in.State = strings.TrimSpace(in.VPA), strings.ToUpper(strings.TrimSpace(in.GSTIN)), strings.TrimSpace(in.State)
	switch {
	case in.Name == "" || len(in.Name) > 100 || strings.ContainsAny(in.Name, "\r\n"):
		return fmt.Errorf("%w: name is required, at most 100 characters", ErrInvalid)
	case in.Email != "" && !validEmail(in.Email):
		return fmt.Errorf("%w: email is not an email address", ErrInvalid)
	case in.Phone != "" && !phoneRE.MatchString(in.Phone):
		return fmt.Errorf("%w: phone must be in international form, like +919876543210", ErrInvalid)
	case in.VPA != "" && !upiqr.ValidVPA(in.VPA):
		return fmt.Errorf("%w: vpa must look like name@bank", ErrInvalid)
	case in.GSTIN != "" && !gstinRE.MatchString(in.GSTIN):
		return fmt.Errorf("%w: gstin is not a GSTIN (15 characters, like 29ABCDE1234F1Z5)", ErrInvalid)
	case in.State != "" && !stateRE.MatchString(in.State):
		return fmt.Errorf("%w: state is a two-digit GST state code, like 29", ErrInvalid)
	}
	if in.GSTIN != "" && in.State == "" {
		in.State = in.GSTIN[:2] // a GSTIN starts with its state code
	}
	return ValidateMetadata(in.Metadata)
}

func validEmail(e string) bool {
	a, err := mail.ParseAddress(e)
	return err == nil && a.Address == e && len(e) <= 120
}

type productIn struct {
	Name    string `json:"name"`
	Desc    string `json:"description"`
	Price   string `json:"price"` // rupees, before GST
	Unit    string `json:"unit"`
	GSTRate *int   `json:"gstRate"`
	HSN     string `json:"hsn"`
	Active  *bool  `json:"active"`
}

func (in *productIn) check() (int64, error) {
	in.Name, in.Desc, in.Unit, in.HSN = strings.TrimSpace(in.Name), strings.TrimSpace(in.Desc), strings.TrimSpace(in.Unit), strings.TrimSpace(in.HSN)
	switch {
	case in.Name == "" || len(in.Name) > 100 || strings.ContainsAny(in.Name, "\r\n"):
		return 0, fmt.Errorf("%w: name is required, at most 100 characters", ErrInvalid)
	case len(in.Desc) > 300:
		return 0, fmt.Errorf("%w: description is at most 300 characters", ErrInvalid)
	case len(in.Unit) > 20:
		return 0, fmt.Errorf("%w: unit is at most 20 characters", ErrInvalid)
	case in.GSTRate != nil && !gstRate[*in.GSTRate]:
		return 0, fmt.Errorf("%w: gstRate is 0, 5, 12, 18 or 28", ErrInvalid)
	case in.HSN != "" && !hsnRE.MatchString(in.HSN):
		return 0, fmt.Errorf("%w: hsn is a 4 to 8 digit HSN or SAC code", ErrInvalid)
	}
	price, err := ParseAmount(in.Price)
	if err != nil {
		return 0, err
	}
	return price, nil
}

// SaveCustomer creates (id empty) or updates a shop's customer.
func (a *App) SaveCustomer(m Merchant, id string, in customerIn) (Customer, error) {
	if err := in.check(); err != nil {
		return Customer{}, err
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	now := a.now()
	c := &Customer{ID: randID("cus_"), MerchantID: m.ID, CreatedAt: now}
	if id != "" {
		old, ok := a.customers[id]
		if !ok || old.MerchantID != m.ID {
			return Customer{}, ErrNotFound
		}
		cp := *old
		c = &cp
	}
	c.Name, c.Email, c.Phone, c.VPA, c.GSTIN, c.State, c.Metadata, c.UpdatedAt = in.Name, in.Email, in.Phone, in.VPA, in.GSTIN, in.State, copyMeta(in.Metadata), now
	if err := a.putDoc(docCustomer, c.ID, storedCustomer{*c, c.MerchantID}); err != nil {
		return Customer{}, err
	}
	a.customers[c.ID] = c
	return *c, nil
}

// SaveProduct creates (id empty) or updates a shop's product.
func (a *App) SaveProduct(m Merchant, id string, in productIn) (Product, error) {
	price, err := in.check()
	if err != nil {
		return Product{}, err
	}
	a.gmu.Lock()
	defer a.gmu.Unlock()
	now := a.now()
	p := &Product{ID: randID("prod_"), MerchantID: m.ID, Active: true, GSTRate: 18, CreatedAt: now}
	if id != "" {
		old, ok := a.products[id]
		if !ok || old.MerchantID != m.ID {
			return Product{}, ErrNotFound
		}
		cp := *old
		p = &cp
	}
	p.Name, p.Desc, p.Price, p.Unit, p.HSN, p.UpdatedAt = in.Name, in.Desc, price, in.Unit, in.HSN, now
	if in.GSTRate != nil {
		p.GSTRate = *in.GSTRate
	}
	if in.Active != nil {
		p.Active = *in.Active
	}
	if err := a.putDoc(docProduct, p.ID, storedProduct{*p, p.MerchantID}); err != nil {
		return Product{}, err
	}
	a.products[p.ID] = p
	return *p, nil
}

// The stored forms keep the shop id, which the API views leave out.
type storedCustomer struct {
	Customer
	Shop string `json:"shop"`
}

type storedProduct struct {
	Product
	Shop string `json:"shop"`
}

// Customers lists a shop's customers by name; q filters by name, email, phone or VPA.
func (a *App) Customers(m Merchant, q string) []Customer {
	q = strings.ToLower(strings.TrimSpace(q))
	a.gmu.Lock()
	defer a.gmu.Unlock()
	out := []Customer{}
	for _, c := range a.customers {
		if c.MerchantID == m.ID && (q == "" || strings.Contains(strings.ToLower(c.Name+" "+c.Email+" "+c.Phone+" "+c.VPA), q)) {
			out = append(out, *c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

// Products lists a shop's products by name; archived ones only when all is set.
func (a *App) Products(m Merchant, all bool) []Product {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	out := []Product{}
	for _, p := range a.products {
		if p.MerchantID == m.ID && (all || p.Active) {
			out = append(out, *p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

func (a *App) customer(m Merchant, id string) (Customer, bool) {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	c, ok := a.customers[id]
	if !ok || c.MerchantID != m.ID {
		return Customer{}, false
	}
	return *c, true
}

func (a *App) product(m Merchant, id string) (Product, bool) {
	a.gmu.Lock()
	defer a.gmu.Unlock()
	p, ok := a.products[id]
	if !ok || p.MerchantID != m.ID {
		return Product{}, false
	}
	return *p, true
}

func (a *App) loadCatalogDocsLocked(ctx context.Context, d DocStore) error {
	cs, err := d.LoadDocs(ctx, docCustomer)
	if err != nil {
		return err
	}
	for _, raw := range cs {
		var s storedCustomer
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("a stored customer cannot be read: %w", err)
		}
		c := s.Customer
		c.MerchantID = s.Shop
		a.customers[c.ID] = &c
	}
	ps, err := d.LoadDocs(ctx, docProduct)
	if err != nil {
		return err
	}
	for _, raw := range ps {
		var s storedProduct
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("a stored product cannot be read: %w", err)
		}
		p := s.Product
		p.MerchantID = s.Shop
		a.products[p.ID] = &p
	}
	return nil
}

func (a *App) catalogRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/customers", func(w http.ResponseWriter, r *http.Request) {
		if m, ok := auth(w, r); ok {
			writeJSON(w, 200, map[string]any{"customers": a.Customers(m, r.URL.Query().Get("q"))})
		}
	})
	mux.HandleFunc("GET /gw/v1/customers/{id}", func(w http.ResponseWriter, r *http.Request) {
		if m, ok := auth(w, r); ok {
			if c, found := a.customer(m, r.PathValue("id")); found {
				writeJSON(w, 200, c)
			} else {
				writeJSON(w, 404, map[string]string{"error": "customer not found"})
			}
		}
	})
	saveCustomer := func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in customerIn
		if !readBody(w, r, &in) {
			return
		}
		c, err := a.SaveCustomer(m, r.PathValue("id"), in)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, c)
	}
	mux.HandleFunc("POST /gw/v1/customers", saveCustomer)
	mux.HandleFunc("POST /gw/v1/customers/{id}", saveCustomer)
	mux.HandleFunc("GET /gw/v1/products", func(w http.ResponseWriter, r *http.Request) {
		if m, ok := auth(w, r); ok {
			writeJSON(w, 200, map[string]any{"products": a.Products(m, r.URL.Query().Get("all") == "true")})
		}
	})
	mux.HandleFunc("GET /gw/v1/products/{id}", func(w http.ResponseWriter, r *http.Request) {
		if m, ok := auth(w, r); ok {
			if p, found := a.product(m, r.PathValue("id")); found {
				writeJSON(w, 200, p)
			} else {
				writeJSON(w, 404, map[string]string{"error": "product not found"})
			}
		}
	})
	saveProduct := func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		var in productIn
		if !readBody(w, r, &in) {
			return
		}
		p, err := a.SaveProduct(m, r.PathValue("id"), in)
		if err != nil {
			gwErr(w, err)
			return
		}
		writeJSON(w, 200, p)
	}
	mux.HandleFunc("POST /gw/v1/products", saveProduct)
	mux.HandleFunc("POST /gw/v1/products/{id}", saveProduct)
}
