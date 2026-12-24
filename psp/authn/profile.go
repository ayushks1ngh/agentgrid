package authn

import (
	"errors"
	"strings"
	"time"
	"unicode"
)

// Profile is what a person tells the welcome questions on their first sign-in
// (ADR-086): it picks the console's language and what it shows first. It holds
// no secret and decides nothing about access.
type Profile struct {
	Name      string    `json:"name,omitempty"`     // what the console calls the person (ADR-098)
	Lang      string    `json:"lang,omitempty"`     // en, hi, ta, bn, mr, te, gu, kn
	Use       string    `json:"use,omitempty"`      // shop, build, agent, explore
	Agent     string    `json:"agent,omitempty"`    // the coding agent they build with, or none
	Business  string    `json:"business,omitempty"` // the shop's or company's name, as they write it
	Onboarded time.Time `json:"onboarded,omitempty"`
}

var (
	profileLangs  = map[string]bool{"en": true, "hi": true, "ta": true, "bn": true, "mr": true, "te": true, "gu": true, "kn": true}
	profileUses   = map[string]bool{"shop": true, "build": true, "agent": true, "explore": true}
	profileAgents = map[string]bool{"": true, "claude-code": true, "cursor": true, "codex": true, "copilot": true, "other": true, "chat": true, "none": true}
)

// SetProfile saves the answers and marks the account as onboarded.
func (s *Service) SetProfile(email string, p Profile) (Profile, error) {
	p.Business = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, strings.TrimSpace(p.Business))
	p.Name = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, strings.TrimSpace(p.Name))
	switch {
	case len([]rune(p.Name)) > 60:
		return Profile{}, errors.New("keep your name under 60 characters")
	case !profileLangs[p.Lang]:
		return Profile{}, errors.New("choose one of the listed languages")
	case !profileUses[p.Use]:
		return Profile{}, errors.New("choose what you will use it for")
	case !profileAgents[p.Agent]:
		return Profile{}, errors.New("choose one of the listed agents")
	case len([]rune(p.Business)) > 80:
		return Profile{}, errors.New("keep the business name under 80 characters")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.find(email)
	if !ok {
		return Profile{}, ErrExpired
	}
	p.Onboarded = a.Profile.Onboarded
	if p.Onboarded.IsZero() {
		p.Onboarded = s.cfg.Now()
	}
	a.Profile = p
	if err := s.store.Put(a); err != nil {
		return Profile{}, err
	}
	// The owner of a shop made at sign-up names it here (ADR-096). The answers are saved even if
	// the name is not taken: the console can rename the shop later.
	if p.Business != "" && a.SelfServe && (a.Role == "" || a.Role == RoleOwner) && s.cfg.NameShop != nil {
		_ = s.cfg.NameShop(a.ShopID, p.Business)
	}
	return p, nil
}

// ProfileOf returns the saved answers; Onboarded is zero until the questions are done.
func (s *Service) ProfileOf(email string) Profile {
	a, _ := s.find(email)
	return a.Profile
}
