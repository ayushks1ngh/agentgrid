package authn

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func (f *fixture) session(email string) Session {
	f.t.Helper()
	ch, err := f.s.Login(email, "a long enough password")
	if err != nil {
		f.t.Fatal(err)
	}
	sess, _, err := f.s.Verify(ch, f.code(email))
	if err != nil {
		f.t.Fatal(err)
	}
	f.now = f.now.Add(31 * time.Second)
	return sess
}

// join accepts an invite and finishes the authenticator, returning the new member's session.
func (f *fixture) join(tok, email string) Session {
	f.t.Helper()
	e, err := f.s.AcceptInvite(tok, "a long enough password")
	if err != nil {
		f.t.Fatal(err)
	}
	if _, _, _, err := f.s.Confirm(e.Token, f.code(email)); err != nil {
		f.t.Fatal(err)
	}
	f.now = f.now.Add(31 * time.Second)
	return f.session(email)
}

func TestTheKeyHolderIsAnOwnerAndInvitesAMemberWithARole(t *testing.T) {
	f := newFixture(t)
	f.register("owner@x.io")
	owner := f.session("owner@x.io")
	if owner.Role != RoleOwner {
		t.Fatalf("key holder role: %q", owner.Role)
	}
	tok, err := f.s.Invite(owner, "fin@x.io", RoleFinance)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Login("fin@x.io", "anything at all here"); err == nil {
		t.Fatal("an invited person signed in before setting up")
	}
	fin := f.join(tok, "fin@x.io")
	if fin.Role != RoleFinance || fin.ShopID != "shop-1" {
		t.Fatalf("member: %+v", fin)
	}
	if _, err := f.s.AcceptInvite(tok, "another long password"); !errors.Is(err, ErrInviteGone) {
		t.Fatalf("an invite was used twice: %v", err)
	}
	team, _ := f.s.Team("shop-1")
	if len(team) != 2 || team[0].Email != "owner@x.io" || team[1].Role != RoleFinance || !team[1].Joined {
		t.Fatalf("team: %+v", team)
	}
}

func TestOnlyOwnersAndAdminsManageAndOnlyOwnersTouchOwners(t *testing.T) {
	f := newFixture(t)
	f.register("owner@x.io")
	owner := f.session("owner@x.io")
	adminTok, _ := f.s.Invite(owner, "admin@x.io", RoleAdmin)
	admin := f.join(adminTok, "admin@x.io")
	supTok, _ := f.s.Invite(owner, "sup@x.io", RoleSupport)
	sup := f.join(supTok, "sup@x.io")

	if _, err := f.s.Invite(sup, "x@x.io", RoleSupport); !errors.Is(err, ErrForbidden) {
		t.Fatalf("support invited: %v", err)
	}
	if _, err := f.s.Invite(admin, "x@x.io", RoleOwner); !errors.Is(err, ErrForbidden) {
		t.Fatalf("an admin made an owner: %v", err)
	}
	if err := f.s.SetRole(admin, "owner@x.io", RoleSupport); !errors.Is(err, ErrForbidden) {
		t.Fatalf("an admin demoted an owner: %v", err)
	}
	if err := f.s.RemoveMember(admin, "owner@x.io"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("an admin removed an owner: %v", err)
	}
	if err := f.s.SetRole(admin, "sup@x.io", RoleDeveloper); err != nil {
		t.Fatalf("admin changing support: %v", err)
	}
	if err := f.s.SetRole(sup, "sup@x.io", RoleOwner); !errors.Is(err, ErrForbidden) {
		t.Fatalf("someone raised their own role: %v", err)
	}
	if err := f.s.SetRole(owner, "sup@x.io", "god"); !errors.Is(err, ErrUnknownRole) {
		t.Fatalf("an unknown role: %v", err)
	}
}

func TestAShopAlwaysKeepsAnOwner(t *testing.T) {
	f := newFixture(t)
	f.register("owner@x.io")
	owner := f.session("owner@x.io")
	if err := f.s.SetRole(owner, "owner@x.io", RoleAdmin); !errors.Is(err, ErrLastOwner) {
		t.Fatalf("the last owner stepped down: %v", err)
	}
	if err := f.s.RemoveMember(owner, "owner@x.io"); !errors.Is(err, ErrLastOwner) {
		t.Fatalf("the last owner was removed: %v", err)
	}
	tok, _ := f.s.Invite(owner, "two@x.io", RoleOwner)
	f.join(tok, "two@x.io")
	if err := f.s.SetRole(owner, "owner@x.io", RoleAdmin); err != nil {
		t.Fatalf("stepping down with another owner: %v", err)
	}
}

func TestARemovedOrChangedMemberIsAffectedAtOnce(t *testing.T) {
	f := newFixture(t)
	f.register("owner@x.io")
	owner := f.session("owner@x.io")
	tok2, _ := f.s.Invite(owner, "dev2@x.io", RoleDeveloper)
	en, _ := f.s.AcceptInvite(tok2, "a long enough password")
	_, _, devTok, err := f.s.Confirm(en.Token, f.code("dev2@x.io"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.SetRole(owner, "dev2@x.io", RoleSupport); err != nil {
		t.Fatal(err)
	}
	if s, ok := f.s.Session(devTok); !ok || s.Role != RoleSupport {
		t.Fatalf("role change not seen on the open session: %+v", s)
	}
	if err := f.s.RemoveMember(owner, "dev2@x.io"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.s.Session(devTok); ok {
		t.Fatal("a removed member's session still works")
	}
}

func TestInvitesStayInTheirShopAndExpire(t *testing.T) {
	f := newFixture(t)
	f.register("owner@x.io")
	owner := f.session("owner@x.io")
	if _, err := f.s.Invite(owner, "owner@x.io", RoleSupport); !errors.Is(err, ErrHasAccount) {
		t.Fatalf("an existing account was invited over: %v", err)
	}
	other := Session{Email: "o@y.io", ShopID: "shop-2", Role: RoleOwner}
	if err := f.s.SetRole(other, "owner@x.io", RoleSupport); !errors.Is(err, ErrInvalid) {
		t.Fatalf("another shop changed a member: %v", err)
	}
	if err := f.s.RemoveMember(other, "owner@x.io"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("another shop removed a member: %v", err)
	}
	tok, _ := f.s.Invite(owner, "late@x.io", RoleSupport)
	f.now = f.now.Add(8 * 24 * time.Hour)
	if _, err := f.s.AcceptInvite(tok, "a long enough password"); !errors.Is(err, ErrInviteGone) {
		t.Fatalf("an old invite worked: %v", err)
	}
}

func TestTeamRoutesInviteAcceptAndRefuse(t *testing.T) {
	f := newFixture(t)
	mux := http.NewServeMux()
	f.s.Routes(mux)
	f.register("owner@x.io")
	lw := post(mux, "/auth/login", `{"email":"owner@x.io","password":"a long enough password"}`, nil, nil)
	vw := post(mux, "/auth/verify", `{"token":"`+between(lw.Body.String(), `"challenge":"`, `"`)+`","code":"`+f.code("owner@x.io")+`"}`, nil, nil)
	sc, csrf := cookieNamed(vw, CookieName), between(vw.Body.String(), `"csrf":"`, `"`)
	if w := post(mux, "/auth/team/invite", `{"email":"sup@x.io","role":"support"}`, []*http.Cookie{sc}, nil); w.Code != 401 {
		t.Fatalf("invite without the CSRF token: %d", w.Code)
	}
	iw := post(mux, "/auth/team/invite", `{"email":"sup@x.io","role":"support"}`, []*http.Cookie{sc}, map[string]string{"X-CSRF": csrf})
	tok := between(iw.Body.String(), `"token":"`, `"`)
	if iw.Code != 200 || tok == "" || !strings.Contains(iw.Body.String(), "#invite=") {
		t.Fatalf("invite: %d %s", iw.Code, iw.Body)
	}
	aw := post(mux, "/auth/invite/accept", `{"token":"`+tok+`","password":"a long enough password"}`, nil, nil)
	if aw.Code != 200 || !strings.Contains(aw.Body.String(), `"secret"`) {
		t.Fatalf("accept: %d %s", aw.Code, aw.Body)
	}
	tw := get(mux, "/auth/team", sc)
	if !strings.Contains(tw.Body.String(), `"email":"sup@x.io"`) || !strings.Contains(tw.Body.String(), `"role":"owner"`) {
		t.Fatalf("team: %s", tw.Body)
	}
	if strings.Contains(tw.Body.String(), "inviteHash") || strings.Contains(tw.Body.String(), "passHash") {
		t.Fatalf("the team list shows secrets: %s", tw.Body)
	}
}

// An account removed or moved behind the service's back (an operator editing the
// store) ends its sessions too: the session is only as good as the account.
func TestASessionIsOnlyAsGoodAsItsAccount(t *testing.T) {
	f := newFixture(t)
	f.register("a@x.io")
	ch, _ := f.s.Login("a@x.io", "a long enough password")
	_, tok, _ := f.s.Verify(ch, f.code("a@x.io"))
	a, _, _ := f.st.Get("a@x.io")
	a.ShopID = "shop-2"
	f.st.Put(a)
	if _, ok := f.s.Session(tok); ok {
		t.Fatal("a session kept its old shop after the account moved")
	}
	a.ShopID = "shop-1"
	f.st.Put(a)
	f.st.Delete("a@x.io")
	if _, ok := f.s.Session(tok); ok {
		t.Fatal("a session outlived its account")
	}
}
