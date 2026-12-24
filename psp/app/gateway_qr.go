package app

import (
	"net/http"

	"github.com/ayushks1ngh/npci/core/upiqr"
	qrcode "github.com/skip2/go-qrcode"
)

// An order's QR code is the standard upi://pay link (ADR-041): the shop's
// address, its name, the amount, and the order's gateway id as tr. Any UPI app
// can read it; on this demo network only the OpenUPI payer app can pay it, and
// it pays through CheckoutPay, the same path and lock as the checkout page, so
// a scanned code adds no new way to move money.

// OrderLink is the link for an order that can still be paid, or ErrConflict.
func (a *App) OrderLink(id string) (string, error) {
	a.gmu.Lock()
	o, ok := a.orders[id]
	if !ok {
		a.gmu.Unlock()
		return "", ErrNotFound
	}
	// A UPI code is for INR only (ADR-068).
	open := o.Status == "CREATED" && len(o.Attempts) == 0 && a.now().Before(o.ExpiresAt) && currencyOf(o.Currency) == "INR"
	amount, note, mid := o.Amount, o.Note, o.MerchantID
	a.gmu.Unlock()
	m, ok := a.merchant(mid)
	if !ok {
		return "", ErrNotFound
	}
	if !open {
		return "", ErrConflict
	}
	return shopLink(m, amount, note, id)
}

// ShopLink is the shop's static code: no amount, no order; the payer types the amount.
func (a *App) ShopLink(m Merchant) (string, error) { return shopLink(m, 0, "", "") }

func shopLink(m Merchant, amount int64, note, ref string) (string, error) {
	name := m.Name
	if b := brandOf(m); b != nil && b.Name != "" {
		name = b.Name
	}
	l := upiqr.Link{PayeeVPA: m.VPA, PayeeName: name, AmountMinor: amount, Note: note, Ref: ref}
	if s, err := l.Build(); err == nil {
		return s, nil
	}
	// A name or note a UPI link cannot carry (too long, odd characters) is left out
	// rather than refusing the code: the address, amount and reference are what pay.
	l.PayeeName, l.Note = "", ""
	return l.Build()
}

// ResolveForPayer parses a scanned link and, when its reference names an order
// of this gateway that is open, for the same shop address and the same amount,
// says so: the payer app then pays that order instead of making a plain payment.
// Anything that does not match exactly is an ordinary payment to the address.
func (a *App) ResolveForPayer(raw string) (QRLink, error) {
	out, err := ResolveLink(raw)
	if err != nil || out.Ref == "" {
		return out, err
	}
	l, _ := upiqr.Parse(raw)
	a.gmu.Lock()
	o, ok := a.orders[out.Ref]
	match := ok && o.Status == "CREATED" && len(o.Attempts) == 0 && a.now().Before(o.ExpiresAt) && o.Amount == l.AmountMinor
	mid := ""
	if ok {
		mid = o.MerchantID
	}
	a.gmu.Unlock()
	if !match {
		return out, nil
	}
	if m, ok := a.merchant(mid); ok && m.VPA == out.Payee {
		out.Order = out.Ref
	}
	return out, nil
}

func writeQR(w http.ResponseWriter, link string) {
	png, err := qrcode.Encode(link, qrcode.Medium, 320)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not draw the code"})
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(png)
}

func (a *App) qrOrderRoutes(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request) (Merchant, bool)) {
	mux.HandleFunc("GET /gw/v1/public/orders/{id}/qr", func(w http.ResponseWriter, r *http.Request) {
		link, err := a.OrderLink(r.PathValue("id"))
		if err != nil {
			writeJSON(w, 404, map[string]string{"error": "this order has no code: it is paid, being paid, over, or unknown"})
			return
		}
		writeQR(w, link)
	})
	mux.HandleFunc("GET /gw/v1/shop/qr", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth(w, r)
		if !ok {
			return
		}
		link, err := a.ShopLink(m)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "could not make the code"})
			return
		}
		if r.URL.Query().Get("format") == "link" {
			writeJSON(w, 200, map[string]string{"link": link, "vpa": m.VPA})
			return
		}
		writeQR(w, link)
	})
}
