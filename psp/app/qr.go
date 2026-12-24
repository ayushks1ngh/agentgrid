package app

import (
	"errors"
	"net/http"

	"github.com/ayushks1ngh/npci/core/upiqr"
	qrcode "github.com/skip2/go-qrcode"
)

// A QR code is only a way to type less. The code carries a upi://pay link
// (core/upiqr); scanning it fills the pay form and the payer still enters their
// PIN, so a code can never move money by itself. The payee's name in a link is
// whatever its author wrote, so the page shows the address from the link as the
// identity and the name only as a hint.

// QRLink is a parsed link as the payer sees it.
type QRLink struct {
	Payee     string `json:"payee"`
	PayeeName string `json:"payeeName,omitempty"`
	Amount    string `json:"amount,omitempty"` // rupees as typed, empty for an open code
	Note      string `json:"note,omitempty"`
	Ref       string `json:"ref,omitempty"`
	Order     string `json:"order,omitempty"` // set when ref is an open order of this gateway for this address and amount
	Link      string `json:"link"`
}

func (a *App) isOwnUser(vpa string) (User, bool) {
	for _, u := range a.cfg.Users {
		if u.VPA == vpa {
			return u, true
		}
	}
	return User{}, false
}

// ReceiveLink builds the link for one of this PSP's own users, so the app does
// not mint codes that name arbitrary addresses.
func (a *App) ReceiveLink(vpa, amount, note, ref string) (string, error) {
	u, ok := a.isOwnUser(vpa)
	if !ok {
		return "", ErrInvalid
	}
	l := upiqr.Link{PayeeVPA: u.VPA, PayeeName: u.Name, Note: note, Ref: ref}
	if amount != "" {
		n, err := upiqr.ParseAmount(amount)
		if err != nil {
			return "", err
		}
		l.AmountMinor = n
	}
	return l.Build()
}

// ResolveLink parses a scanned or pasted link.
func ResolveLink(raw string) (QRLink, error) {
	l, err := upiqr.Parse(raw)
	if err != nil {
		return QRLink{}, err
	}
	out := QRLink{Payee: l.PayeeVPA, PayeeName: l.PayeeName, Note: l.Note, Ref: l.Ref, Link: raw}
	if l.AmountMinor > 0 {
		out.Amount = upiqr.FormatAmount(l.AmountMinor)
	}
	return out, nil
}

func (a *App) qrRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/qr/link", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		link, err := a.ReceiveLink(q.Get("vpa"), q.Get("amount"), q.Get("note"), q.Get("ref"))
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": qrError(err)})
			return
		}
		writeJSON(w, 200, map[string]string{"link": link})
	})
	mux.HandleFunc("GET /api/qr/image", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		link, err := a.ReceiveLink(q.Get("vpa"), q.Get("amount"), q.Get("note"), q.Get("ref"))
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": qrError(err)})
			return
		}
		png, err := qrcode.Encode(link, qrcode.Medium, 320)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": "could not draw the code"})
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(png)
	})
	mux.HandleFunc("POST /api/qr/resolve", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Link string `json:"link"`
		}
		if !readBody(w, r, &in) {
			return
		}
		l, err := a.ResolveForPayer(in.Link)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": qrError(err)})
			return
		}
		writeJSON(w, 200, l)
	})
}

// qrError gives the customer a reason without echoing what they sent.
func qrError(err error) string {
	switch {
	case errors.Is(err, upiqr.ErrInvalid):
		return err.Error()
	case errors.Is(err, ErrInvalid):
		return "that address is not one of ours"
	}
	return "could not make the code"
}
