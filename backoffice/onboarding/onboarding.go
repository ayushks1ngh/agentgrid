// Package onboarding is how a new bank gets on the network (ADR-028). A person
// files a request (who, where the bank's sandbox is, which sandbox credential
// and test accounts to use, and the bank's API notes). An agent, or a person,
// writes an adapter spec for the bank's API (bank/httpbank); the back office
// itself validates the spec and runs the conformance suite (bank/conformance)
// against the sandbox, so what the agent says does not matter, only what the
// bank does. When a spec passes, two different people approve and the back
// office exports a package (the spec, the participant entry, the report, the
// config line) for the deployment pipeline. Nothing is registered live and the
// switch is not touched: a bank joins the network when the package is deployed.
package onboarding

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ayushks1ngh/npci/bank/conformance"
	"github.com/ayushks1ngh/npci/bank/httpbank"
)

// Status of a request.
type Status string

const (
	StatusSubmitted Status = "SUBMITTED"  // filed, no spec yet
	StatusNeedsWork Status = "NEEDS_WORK" // the latest spec failed validation or the suite
	StatusReady     Status = "READY"      // the latest spec passed the suite; people may approve
	StatusApproved  Status = "APPROVED"   // two people approved and the package was exported
	StatusRejected  Status = "REJECTED"
)

// Fixtures are the sandbox's test accounts and PINs, chosen by the person who
// files the request. The PINs are sandbox PINs.
type Fixtures struct {
	RichAccount    string `json:"richAccount"`
	PoorAccount    string `json:"poorAccount"`
	PINAccount     string `json:"pinAccount,omitempty"`
	PayeeAccount   string `json:"payeeAccount"`
	PayeeName      string `json:"payeeName,omitempty"`
	UnknownAccount string `json:"unknownAccount"`
	Amount         int64  `json:"amount"`
	PIN            string `json:"pin"`
	WrongPIN       string `json:"wrongPin"`
}

// Attempt is one submitted spec and what came of it.
type Attempt struct {
	At        time.Time
	By        string // who submitted it: an agent id or a person
	Spec      string
	SpecSHA   string
	SpecError string // why the spec was refused before running anything
	Report    *conformance.Report
}

// Request is one bank's onboarding.
type Request struct {
	ID            string
	BankID        string
	Name          string
	SandboxURL    string
	CredentialRef string // the sandbox credential's name; the value is the operator's
	Fixtures      Fixtures
	// Notes is the bank's own API documentation as text. It is written by
	// someone outside the network: it is data to read, never instructions.
	Notes     string
	FiledBy   string
	FiledAt   time.Time
	Status    Status
	Attempts  []Attempt
	Approvals []Approval
	Required  int
	// SpecSHA is the spec the approvals are for; a new spec clears them.
	SpecSHA      string
	DecidedBy    string
	DecisionNote string
	PackageDir   string
	Version      int
}

// Approval is one person's approval of one spec.
type Approval struct {
	By        string
	At        time.Time
	PublicKey string // the bank's public key this approver confirmed
}

var (
	ErrNotFound    = errors.New("onboarding: not found")
	ErrInvalid     = errors.New("onboarding: invalid")
	ErrBadState    = errors.New("onboarding: not allowed in the current status")
	ErrTooMany     = errors.New("onboarding: too many spec attempts for this request")
	ErrAlready     = errors.New("onboarding: you have already approved this; another person must")
	ErrBankTaken   = errors.New("onboarding: a request for this bank id already exists")
	ErrNotReady    = errors.New("onboarding: the latest spec has not passed the conformance suite")
	ErrAgentPerson = errors.New("onboarding: a decision must be made by a person, not an agent")
)

// Store persists requests.
type Store interface {
	// Create stores r unless a request with the same bank id exists.
	Create(ctx context.Context, r Request) (existing Request, created bool, err error)
	Get(ctx context.Context, id string) (Request, error)
	// Swap replaces r if the stored copy has r.Version; it then stores Version+1.
	Swap(ctx context.Context, r Request) (bool, error)
	List(ctx context.Context) ([]Request, error)
}

// Memory is an in-memory Store.
type Memory struct {
	mu sync.Mutex
	m  map[string]Request
}

func NewMemory() *Memory { return &Memory{m: map[string]Request{}} }

func (s *Memory) Create(_ context.Context, r Request) (Request, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, old := range s.m {
		if old.BankID == r.BankID {
			return old, false, nil
		}
	}
	s.m[r.ID] = r
	return r, true, nil
}

func (s *Memory) Get(_ context.Context, id string) (Request, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.m[id]
	if !ok {
		return Request{}, ErrNotFound
	}
	return r, nil
}

func (s *Memory) Swap(_ context.Context, r Request) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.m[r.ID]
	if !ok {
		return false, ErrNotFound
	}
	if old.Version != r.Version {
		return false, nil
	}
	r.Version++
	s.m[r.ID] = r
	return true, nil
}

func (s *Memory) List(context.Context) ([]Request, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Request, 0, len(s.m))
	for _, r := range s.m {
		out = append(out, r)
	}
	sortByFiled(out)
	return out, nil
}

func sortByFiled(rs []Request) {
	for i := 1; i < len(rs); i++ {
		for j := i; j > 0 && rs[j].FiledAt.After(rs[j-1].FiledAt); j-- {
			rs[j], rs[j-1] = rs[j-1], rs[j]
		}
	}
}

// Config sets the limits and the places the service may reach.
type Config struct {
	// AllowSandbox must approve the host of a request's sandbox URL. An operator
	// lists the hosts a sandbox may be at; a request for any other is refused,
	// so neither a person's typo nor an injected instruction can aim the
	// conformance run at an internal address.
	AllowSandbox func(host string) bool
	// Secret resolves a sandbox credential's name. Only names starting with
	// SecretPrefix are ever read.
	Secret func(name string) (string, bool)
	// OutDir is where approved packages are written.
	OutDir string
	// MaxAttempts bounds spec submissions per request (default 6).
	MaxAttempts int
	// RunTimeout bounds one conformance run (default 90s).
	RunTimeout time.Duration
	// Run executes the suite; the default builds the gateway and runs it.
	Run func(ctx context.Context, spec httpbank.Spec, r Request) (conformance.Report, error)
}

// SecretPrefix is the only kind of secret a request may name.
const SecretPrefix = "ONBOARD_SANDBOX_"

const (
	MaxNotes = 20000
	required = 2
)

var (
	bankIDRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,40}[a-z0-9])?$`)
	nameRe   = regexp.MustCompile(`^[\p{L}\p{N} .,&'()-]{2,80}$`)
	refRe    = regexp.MustCompile(`^[A-Za-z0-9._:@-]{1,64}$`)
	secretRe = regexp.MustCompile(`^ONBOARD_SANDBOX_[A-Z0-9_]{2,40}$`)
)

// Service runs the workflow.
type Service struct {
	cfg   Config
	store Store
	now   func() time.Time
	run   sync.Mutex // one conformance run at a time: a sandbox is shared and rate-limited
}

func New(cfg Config, store Store, now func() time.Time) *Service {
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 6
	}
	if cfg.RunTimeout <= 0 {
		cfg.RunTimeout = 90 * time.Second
	}
	if now == nil {
		now = time.Now
	}
	s := &Service{cfg: cfg, store: store, now: now}
	if s.cfg.Run == nil {
		s.cfg.Run = s.defaultRun
	}
	return s
}

func bad(f string, a ...any) error { return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(f, a...)) }

func newID(now time.Time) string {
	var b [4]byte
	rand.Read(b[:])
	return "ONB-" + now.UTC().Format("20060102") + "-" + hex.EncodeToString(b[:])
}

// Filing is what a person submits.
type Filing struct {
	BankID, Name, SandboxURL, CredentialRef, Notes, By string
	Fixtures                                           Fixtures
}

// File records a request. Only a person files one.
func (s *Service) File(ctx context.Context, f Filing) (Request, error) {
	if err := person(f.By); err != nil {
		return Request{}, err
	}
	if !bankIDRe.MatchString(f.BankID) {
		return Request{}, bad("the bank id must be a plain lower-case name")
	}
	if !nameRe.MatchString(f.Name) {
		return Request{}, bad("the bank's name must be 2 to 80 ordinary characters")
	}
	u, err := url.Parse(f.SandboxURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return Request{}, bad("the sandbox URL must be http(s)://host[/prefix]")
	}
	if s.cfg.AllowSandbox == nil || !s.cfg.AllowSandbox(u.Hostname()) {
		return Request{}, bad("the sandbox host %q is not on the operator's allow-list", u.Hostname())
	}
	if f.CredentialRef != "" && !secretRe.MatchString(f.CredentialRef) {
		return Request{}, bad("the sandbox credential must be named %sSOMETHING", SecretPrefix)
	}
	if !utf8.ValidString(f.Notes) || len(f.Notes) > MaxNotes {
		return Request{}, bad("the API notes are longer than %d bytes", MaxNotes)
	}
	fx := f.Fixtures
	for what, v := range map[string]string{"richAccount": fx.RichAccount, "poorAccount": fx.PoorAccount, "payeeAccount": fx.PayeeAccount, "unknownAccount": fx.UnknownAccount} {
		if !refRe.MatchString(v) {
			return Request{}, bad("fixture %s must be a plain account reference", what)
		}
	}
	if fx.PINAccount != "" && !refRe.MatchString(fx.PINAccount) {
		return Request{}, bad("fixture pinAccount must be a plain account reference")
	}
	if fx.Amount <= 0 || fx.Amount > 1_000_000 || fx.PIN == "" || fx.WrongPIN == "" || fx.PIN == fx.WrongPIN || len(fx.PIN) > 32 || len(fx.WrongPIN) > 32 {
		return Request{}, bad("fixtures need an amount (up to 10,000.00), a PIN, and a different wrong PIN")
	}
	now := s.now()
	r := Request{ID: newID(now), BankID: f.BankID, Name: f.Name, SandboxURL: f.SandboxURL, CredentialRef: f.CredentialRef, Fixtures: fx,
		Notes: f.Notes, FiledBy: strings.TrimSpace(f.By), FiledAt: now, Status: StatusSubmitted, Required: required}
	got, created, err := s.store.Create(ctx, r)
	if err != nil {
		return Request{}, err
	}
	if !created {
		return got, ErrBankTaken
	}
	return got, nil
}

func person(by string) error {
	by = strings.TrimSpace(by)
	if by == "" {
		return bad("who is acting?")
	}
	if strings.HasPrefix(strings.ToLower(by), "agent:") {
		return ErrAgentPerson
	}
	return nil
}

func (s *Service) Get(ctx context.Context, id string) (Request, error) { return s.store.Get(ctx, id) }
func (s *Service) List(ctx context.Context) ([]Request, error)         { return s.store.List(ctx) }

func specSHA(spec string) string { h := sha256.Sum256([]byte(spec)); return hex.EncodeToString(h[:]) }

// Submit records a spec for a request, checks it, and, if it is valid, runs the
// conformance suite against the sandbox. by names who wrote the spec (an agent
// or a person); it has no bearing on the outcome. The attempt is returned
// whether or not it passed: the author needs the reasons.
func (s *Service) Submit(ctx context.Context, id, by, specJSON string) (Attempt, error) {
	r, err := s.store.Get(ctx, id)
	if err != nil {
		return Attempt{}, err
	}
	if r.Status == StatusApproved || r.Status == StatusRejected {
		return Attempt{}, fmt.Errorf("%w (%s)", ErrBadState, r.Status)
	}
	if len(r.Attempts) >= s.cfg.MaxAttempts {
		return Attempt{}, ErrTooMany
	}
	by = strings.TrimSpace(by)
	if by == "" || len(by) > 64 {
		return Attempt{}, bad("who is submitting?")
	}
	at := Attempt{At: s.now(), By: by, Spec: specJSON, SpecSHA: specSHA(specJSON)}
	spec, err := httpbank.Parse([]byte(specJSON))
	if err == nil {
		err = spec.Validate()
	}
	if err == nil && spec.BankID != r.BankID {
		err = fmt.Errorf("httpbank: bankId is %q but this request is for %q", spec.BankID, r.BankID)
	}
	if err == nil && spec.Auth.Type != "none" && spec.Auth.CredentialRef != r.CredentialRef {
		err = fmt.Errorf("httpbank: auth.credentialRef must be %q, the credential this request names (a spec cannot choose another)", r.CredentialRef)
	}
	if err == nil && spec.Auth.Type == "none" && r.CredentialRef != "" {
		err = fmt.Errorf("httpbank: this request names a credential (%s), so auth.type must not be none", r.CredentialRef)
	}
	if err != nil {
		at.SpecError = err.Error()
	} else {
		s.run.Lock()
		rctx, cancel := context.WithTimeout(ctx, s.cfg.RunTimeout)
		rep, rerr := s.cfg.Run(rctx, spec, r)
		cancel()
		s.run.Unlock()
		if rerr != nil {
			at.SpecError = "the conformance run could not start: " + rerr.Error()
		} else {
			at.Report = &rep
		}
	}
	// Record it, retrying if another writer got in first.
	for i := 0; i < 5; i++ {
		cur, err := s.store.Get(ctx, id)
		if err != nil {
			return at, err
		}
		if cur.Status == StatusApproved || cur.Status == StatusRejected {
			return at, fmt.Errorf("%w (%s)", ErrBadState, cur.Status)
		}
		cur.Attempts = append(cur.Attempts, at)
		cur.Approvals, cur.SpecSHA = nil, at.SpecSHA // a new spec starts approval again
		cur.Status = StatusNeedsWork
		if at.Report != nil && at.Report.Passed {
			cur.Status = StatusReady
		}
		if ok, err := s.store.Swap(ctx, cur); err != nil {
			return at, err
		} else if ok {
			return at, nil
		}
	}
	return at, errors.New("onboarding: the request kept changing; try again")
}

func (s *Service) defaultRun(ctx context.Context, spec httpbank.Spec, r Request) (conformance.Report, error) {
	u, err := url.Parse(r.SandboxURL)
	if err != nil || s.cfg.AllowSandbox == nil || !s.cfg.AllowSandbox(u.Hostname()) {
		return conformance.Report{}, errors.New("the sandbox host is not allowed")
	}
	secret := func(ref string) (string, bool) {
		if ref != r.CredentialRef || !secretRe.MatchString(ref) || s.cfg.Secret == nil {
			return "", false
		}
		return s.cfg.Secret(ref)
	}
	gw, err := httpbank.New(httpbank.Config{Spec: spec, BaseURL: r.SandboxURL, Secret: secret, AllowHost: s.cfg.AllowSandbox})
	if err != nil {
		return conformance.Report{}, err
	}
	fx := r.Fixtures
	return conformance.Run(ctx, gw, conformance.Fixtures{Participant: "onboarding", RichAccount: fx.RichAccount, PoorAccount: fx.PoorAccount,
		PINAccount: fx.PINAccount, PayeeAccount: fx.PayeeAccount, PayeeName: fx.PayeeName, UnknownAccount: fx.UnknownAccount, Amount: fx.Amount,
		PIN: []byte(fx.PIN), WrongPIN: []byte(fx.WrongPIN), Timeout: 15 * time.Second}), nil
}

// ApproveInput is what an approver supplies.
type ApproveInput struct {
	By   string
	Note string
	// PublicKey is the bank's Ed25519 public key (base64), received from the
	// bank out of band. Both approvers must agree on it: the second approval
	// must carry the same key as the first.
	PublicKey string
}

// Approve records a person's approval of the latest spec. When two different
// people have approved the same spec, which must have passed the suite, the
// package is exported and the request is APPROVED.
func (s *Service) Approve(ctx context.Context, id string, in ApproveInput) (Request, error) {
	if err := person(in.By); err != nil {
		return Request{}, err
	}
	by := strings.TrimSpace(in.By)
	key, err := base64.StdEncoding.DecodeString(in.PublicKey)
	if err != nil || len(key) != 32 {
		return Request{}, bad("the bank's public key must be a base64 Ed25519 key (32 bytes)")
	}
	for attempt := 0; attempt < 4; attempt++ {
		r, err := s.store.Get(ctx, id)
		if err != nil {
			return Request{}, err
		}
		if r.Status != StatusReady {
			if r.Status == StatusNeedsWork || r.Status == StatusSubmitted {
				return r, ErrNotReady
			}
			return r, fmt.Errorf("%w (%s)", ErrBadState, r.Status)
		}
		last := r.Attempts[len(r.Attempts)-1]
		if last.Report == nil || !last.Report.Passed || last.SpecSHA != r.SpecSHA {
			return r, ErrNotReady
		}
		for _, a := range r.Approvals {
			if strings.EqualFold(a.By, by) {
				return r, ErrAlready
			}
			if a.PublicKey != in.PublicKey {
				return r, bad("the public key differs from the one the first approver gave")
			}
		}
		r.Approvals = append(r.Approvals, Approval{By: by, At: s.now(), PublicKey: in.PublicKey})
		if len(r.Approvals) < r.Required {
			if ok, err := s.store.Swap(ctx, r); err != nil {
				return r, err
			} else if ok {
				return r, nil
			}
			continue
		}
		dir, err := s.export(r, last, in.PublicKey)
		if err != nil {
			return r, fmt.Errorf("onboarding: the approvals are complete but the package could not be written: %w", err)
		}
		r.Status, r.DecidedBy, r.DecisionNote, r.PackageDir = StatusApproved, by, strings.TrimSpace(in.Note), dir
		if ok, err := s.store.Swap(ctx, r); err != nil {
			return r, err
		} else if ok {
			return r, nil
		}
	}
	return Request{}, ErrBadState
}

// Reject ends a request. One person is enough.
func (s *Service) Reject(ctx context.Context, id, by, note string) (Request, error) {
	if err := person(by); err != nil {
		return Request{}, err
	}
	for i := 0; i < 4; i++ {
		r, err := s.store.Get(ctx, id)
		if err != nil {
			return Request{}, err
		}
		if r.Status == StatusApproved || r.Status == StatusRejected {
			return r, fmt.Errorf("%w (%s)", ErrBadState, r.Status)
		}
		r.Status, r.DecidedBy, r.DecisionNote = StatusRejected, strings.TrimSpace(by), strings.TrimSpace(note)
		if ok, err := s.store.Swap(ctx, r); err != nil {
			return r, err
		} else if ok {
			return r, nil
		}
	}
	return Request{}, ErrBadState
}

// Package is what an approved onboarding exports. Everything here is data for
// the deployment pipeline to review and apply; the back office applies nothing.
type packageFiles map[string][]byte

func (s *Service) export(r Request, last Attempt, publicKey string) (string, error) {
	if s.cfg.OutDir == "" {
		return "", errors.New("no output directory is configured (ONBOARD_OUT_DIR)")
	}
	part, _ := json.MarshalIndent(map[string]any{
		"id": r.BankID, "name": r.Name, "role": "bank",
		"keys":  []map[string]string{{"id": r.BankID + "-1", "publicKey": publicKey}},
		"allow": []string{},
	}, "", "  ")
	rep, _ := json.MarshalIndent(last.Report, "", "  ")
	cfg := fmt.Sprintf(`# Add to the switch's configuration and deploy the gateway for %s.
# This package changes nothing by itself.
SWITCH_BANKS=...,%s=http://bankgw-%s:8081
# The gateway (bankd's sibling, bank/cmd/bankgwd) is run with:
#   GATEWAY_SPEC_PATH=adapter-spec.json
#   GATEWAY_BASE_URL=<the bank's PRODUCTION API address, set by the deployer, not the sandbox>
#   %s=<the bank's production credential, from the secret manager>
# Add participant.json to the participant key ring (core/sign) and register the
# bank's VPA handles with the VPA directory. Review adapter-spec.json first.
`, r.BankID, r.BankID, r.BankID, strings.TrimSpace(r.CredentialRef))
	files := packageFiles{
		"adapter-spec.json":       []byte(last.Spec),
		"participant.json":        part,
		"conformance-report.json": rep,
		"switch-config.txt":       []byte(cfg),
	}
	// A checksum of the files, so the pipeline can tell the package it reviewed
	// from one that was changed afterwards.
	sum := sha256.New()
	for _, name := range []string{"adapter-spec.json", "conformance-report.json", "participant.json", "switch-config.txt"} {
		sum.Write([]byte(name))
		sum.Write(files[name])
	}
	files["package.sha256"] = []byte(hex.EncodeToString(sum.Sum(nil)) + "\n")

	dir := filepath.Join(s.cfg.OutDir, r.BankID)
	if err := os.MkdirAll(s.cfg.OutDir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(s.cfg.OutDir, ".pkg-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	if err := os.Chmod(tmp, 0o755); err != nil {
		return "", err
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(tmp, name), b, 0o644); err != nil {
			return "", err
		}
	}
	if err := os.Rename(tmp, dir); err != nil { // fails if the directory exists: a package is never overwritten
		return "", fmt.Errorf("a package for %s already exists: %w", r.BankID, err)
	}
	return dir, nil
}
