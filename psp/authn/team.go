package authn

import (
	"errors"
	"sort"
	"strings"
	"time"
)

// Teams (ADR-046): every account belongs to one shop with one role. The
// person who proves the shop with its API key is an owner; others join by an
// invite from an owner or admin and set up their own password and second
// factor. A session's role is read from the account on every request, so a
// change or a removal takes effect at once.

// Roles, from most to least power.
const (
	RoleOwner     = "owner"
	RoleAdmin     = "admin"
	RoleFinance   = "finance"
	RoleSupport   = "support"
	RoleDeveloper = "developer"
)

var roles = map[string]bool{RoleOwner: true, RoleAdmin: true, RoleFinance: true, RoleSupport: true, RoleDeveloper: true}

// ValidRole says whether r is a role.
func ValidRole(r string) bool { return roles[r] }

// roleOf reads an account's role; accounts from before roles are owners (they proved the key).
func roleOf(a Account) string {
	if a.Role == "" {
		return RoleOwner
	}
	return a.Role
}

var (
	ErrForbidden   = errors.New("Your role does not allow that.")
	ErrLastOwner   = errors.New("A shop needs at least one owner. Make someone else an owner first.")
	ErrHasAccount  = errors.New("That email already has an account.")
	ErrInviteGone  = errors.New("This invite does not work any more. Ask for a new one.")
	ErrUnknownRole = errors.New("Choose one of: owner, admin, finance, support, developer.")
)

const inviteFor = 7 * 24 * time.Hour

// Member is what the team page shows about a person.
type Member struct {
	Email    string    `json:"email"`
	Role     string    `json:"role"`
	Joined   bool      `json:"joined"` // false: invited, not set up yet
	Google   bool      `json:"google"`
	Passkeys int       `json:"passkeys"`
	Since    time.Time `json:"since"`
}

// Team lists a shop's people, owners first.
func (s *Service) Team(shopID string) ([]Member, error) {
	accts, err := s.store.ByShop(shopID)
	if err != nil {
		return nil, err
	}
	rank := map[string]int{RoleOwner: 0, RoleAdmin: 1, RoleFinance: 2, RoleSupport: 3, RoleDeveloper: 4}
	out := []Member{}
	for _, a := range accts {
		if !a.TOTPConfirmed && a.InviteHash == "" && a.InvitedBy == "" {
			continue // a key sign-up that never finished
		}
		out = append(out, Member{Email: a.Email, Role: roleOf(a), Joined: a.TOTPConfirmed, Google: a.GoogleSub != "", Passkeys: len(a.Passkeys), Since: a.Created})
	}
	sort.Slice(out, func(i, j int) bool {
		if rank[out[i].Role] != rank[out[j].Role] {
			return rank[out[i].Role] < rank[out[j].Role]
		}
		return out[i].Email < out[j].Email
	})
	return out, nil
}

// manages says whether actor (an owner or admin) may act on a member with role
// target, or give role give. Only owners touch owners.
func manages(actor, target, give string) bool {
	switch actor {
	case RoleOwner:
		return true
	case RoleAdmin:
		return target != RoleOwner && give != RoleOwner
	}
	return false
}

// Invite makes a pending account for email in the actor's shop and returns the
// invite token (for a link). The invitee sets their own password and second factor.
func (s *Service) Invite(actor Session, email, role string) (string, error) {
	email = normEmail(email)
	if !ValidRole(role) {
		return "", ErrUnknownRole
	}
	if !manages(actor.Role, "", role) {
		return "", ErrForbidden
	}
	if err := checkEmail(email); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok, err := s.store.Get(email)
	if err != nil {
		return "", err
	}
	if ok && (a.TOTPConfirmed || a.ShopID != actor.ShopID) {
		return "", ErrHasAccount
	}
	sec, dig := token()
	inv := Account{Email: email, ShopID: actor.ShopID, Role: role, InviteHash: dig, InviteExp: s.cfg.Now().Add(inviteFor), InvitedBy: actor.Email, Created: s.cfg.Now()}
	if err := s.store.Put(inv); err != nil {
		return "", err
	}
	return linkToken(email, sec), nil
}

// AcceptInvite sets the invitee's password and starts their authenticator
// enrolment; the invite works once.
func (s *Service) AcceptInvite(tok, password string) (Enrolment, error) {
	email, sec, ok := parseLink(tok)
	if !ok {
		return Enrolment{}, ErrInviteGone
	}
	if err := ValidatePassword(email, password); err != nil {
		return Enrolment{}, err
	}
	s.mu.Lock()
	a, ok, err := s.store.Get(email)
	if err != nil {
		s.mu.Unlock()
		return Enrolment{}, err
	}
	if !ok || a.TOTPConfirmed || a.InviteHash == "" || s.cfg.Now().After(a.InviteExp) || !equalDigest(sec, a.InviteHash) {
		s.mu.Unlock()
		return Enrolment{}, ErrInviteGone
	}
	s.mu.Unlock()
	hash, err := HashPassword(password, s.cfg.Iterations)
	if err != nil {
		return Enrolment{}, err
	}
	// The invite came to this address, so it is a confirmed email.
	return s.enrol(Account{Email: email, ShopID: a.ShopID, Role: a.Role, PassHash: hash, EmailVerified: true, InvitedBy: a.InvitedBy})
}

// SetRole changes a member's role.
func (s *Service) SetRole(actor Session, email, role string) error {
	if !ValidRole(role) {
		return ErrUnknownRole
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok, err := s.store.Get(email)
	if err != nil {
		return err
	}
	if !ok || a.ShopID != actor.ShopID {
		return ErrInvalid
	}
	if !manages(actor.Role, roleOf(a), role) {
		return ErrForbidden
	}
	if roleOf(a) == RoleOwner && role != RoleOwner {
		if err := s.keepAnOwner(actor.ShopID, a.Email); err != nil {
			return err
		}
	}
	a.Role = role
	return s.store.Put(a)
}

// RemoveMember deletes a member (or a pending invite) and ends their sessions.
func (s *Service) RemoveMember(actor Session, email string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok, err := s.store.Get(email)
	if err != nil {
		return err
	}
	if !ok || a.ShopID != actor.ShopID {
		return ErrInvalid
	}
	if !manages(actor.Role, roleOf(a), "") {
		return ErrForbidden
	}
	if roleOf(a) == RoleOwner && a.TOTPConfirmed {
		if err := s.keepAnOwner(actor.ShopID, a.Email); err != nil {
			return err
		}
	}
	if err := s.store.Delete(a.Email); err != nil {
		return err
	}
	return s.cfg.Sessions.DeleteSessionsFor(a.Email)
}

// keepAnOwner refuses a change that would leave the shop with no working owner.
func (s *Service) keepAnOwner(shopID, leaving string) error {
	accts, err := s.store.ByShop(shopID)
	if err != nil {
		return err
	}
	for _, b := range accts {
		if b.Email != leaving && b.TOTPConfirmed && roleOf(b) == RoleOwner {
			return nil
		}
	}
	return ErrLastOwner
}

func checkEmail(email string) error {
	if len(email) > 120 || !strings.Contains(email, "@") || strings.ContainsAny(email, " \r\n<>") {
		return errors.New("Enter a valid email address.")
	}
	return nil
}

func equalDigest(secret, digest string) bool {
	return len(digest) == 64 && digestOf(secret) == digest
}
