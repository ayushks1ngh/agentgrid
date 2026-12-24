package authn

import (
	"errors"
	"testing"
)

// ADR-096: a person who signs up without a shop id and API key gets a shop of their own.
func TestSignupWithoutAShopMakesOne(t *testing.T) {
	f := newFixture(t)
	made, named := 0, map[string]string{}
	f.s.cfg.NewShop = func(email string) (string, error) { made++; return "new-shop-" + string(rune('0'+made)), nil }
	f.s.cfg.NameShop = func(id, name string) error { named[id] = name; return nil }

	e, err := f.s.Signup("new@x.io", "a long enough password", "", "")
	if err != nil {
		t.Fatal(err)
	}
	a, _, _ := f.st.Get("new@x.io")
	if a.ShopID != "new-shop-1" || !a.SelfServe || a.Role != RoleOwner {
		t.Fatalf("the account should own its new shop: %+v", a)
	}
	// Starting again before finishing keeps the same shop, not a second one.
	if _, err := f.s.Signup("new@x.io", "another long password", "", ""); err != nil {
		t.Fatal(err)
	}
	if a, _, _ = f.st.Get("new@x.io"); a.ShopID != "new-shop-1" || made != 1 {
		t.Fatalf("a repeat sign-up made another shop: %s, %d made", a.ShopID, made)
	}
	_ = e
	// The welcome questions name the shop.
	if _, err := f.s.SetProfile("new@x.io", Profile{Lang: "en", Use: "shop", Business: "Chai Corner"}); err != nil {
		t.Fatal(err)
	}
	if named["new-shop-1"] != "Chai Corner" {
		t.Fatalf("the shop was not named: %v", named)
	}
}

func TestSignupStillProvesAnExistingShop(t *testing.T) {
	f := newFixture(t)
	f.s.cfg.NewShop = func(string) (string, error) { t.Fatal("no shop should be made"); return "", nil }
	f.s.cfg.NameShop = func(string, string) error { t.Fatal("an operator's shop is not renamed here"); return nil }
	if _, err := f.s.Signup("a@x.io", "a long enough password", "shop-1", ""); !errors.Is(err, ErrShop) {
		t.Fatalf("an id without its key: %v", err)
	}
	if _, err := f.s.Signup("a@x.io", "a long enough password", "", "sk_good"); !errors.Is(err, ErrShop) {
		t.Fatalf("a key without its id: %v", err)
	}
	if _, err := f.s.Signup("a@x.io", "a long enough password", "shop-1", "sk_good"); err != nil {
		t.Fatal(err)
	}
	a, _, _ := f.st.Get("a@x.io")
	if a.ShopID != "shop-1" || a.SelfServe {
		t.Fatalf("joined the wrong way: %+v", a)
	}
	// Someone who proved a shop and then retries with nothing gets a new shop, never that one.
	made := false
	f.s.cfg.NewShop = func(string) (string, error) { made = true; return "fresh", nil }
	if _, err := f.s.Signup("a@x.io", "a long enough password", "", ""); err != nil {
		t.Fatal(err)
	}
	if a, _, _ = f.st.Get("a@x.io"); a.ShopID != "fresh" || !made {
		t.Fatalf("a retry without a key kept the proved shop: %+v", a)
	}
	if _, err := f.s.SetProfile("a@x.io", Profile{Lang: "en", Use: "shop"}); err != nil { // no name: nothing to rename
		t.Fatal(err)
	}
}

func TestSignupWithoutAShopNeedsSelfServe(t *testing.T) {
	f := newFixture(t) // NewShop is nil
	if _, err := f.s.Signup("a@x.io", "a long enough password", "", ""); !errors.Is(err, ErrNoSelfServe) {
		t.Fatalf("without self-serve an empty shop must be refused: %v", err)
	}
}
