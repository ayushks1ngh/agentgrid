// Command signkeys makes development keys and a key ring for message signing
// (ADR-023). Private keys are written to the directory with mode 0600; the ring
// holds only public keys. Do not use these keys outside development: production
// keys come from a key ceremony and live in a KMS or HSM.
//
//	signkeys -dir keys psp-alpha:psp switch-1:switch bank-a:bank backoffice:backoffice
//	signkeys -dir keys -rotate psp-alpha         # add a second key; revoke the old one later
//	signkeys -dir keys -revoke psp-alpha-1
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ayushks1ngh/npci/core/sign"
)

// Roles and what each may call. A bank calls nothing; a client such as pay-cli or loadgen is a PSP.
var allow = map[string][]string{
	"psp":        {"/openupi.v1.SwitchService/*"},
	"switch":     {"/openupi.v1.BankService/*", "/openupi.v1.PspCallbackService/*"},
	"bank":       {},
	"backoffice": {"/openupi.v1.BankService/Report", "/openupi.v1.PspCallbackService/NotifyStatus"},
}

// devReadable loosens private key files to 0644 so containers running as a
// different user can read them from a mounted directory. Never for real keys.
var devReadable bool

func main() {
	dir := flag.String("dir", "keys", "directory for private keys and the key ring")
	ringName := flag.String("ring", "keyring.json", "key ring file name inside -dir")
	rotate := flag.String("rotate", "", "add a new key for this participant to the existing ring")
	revoke := flag.String("revoke", "", "mark this key id revoked in the existing ring")
	flag.BoolVar(&devReadable, "dev-readable", false, "DEVELOPMENT ONLY: make private keys world-readable so a non-root container can read a mounted key")
	flag.Parse()
	if err := run(*dir, *ringName, *rotate, *revoke, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, "signkeys:", err)
		os.Exit(1)
	}
}

func run(dir, ringName, rotate, revoke string, args []string) error {
	dirMode := os.FileMode(0o700)
	if devReadable {
		dirMode = 0o755
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	ringPath := filepath.Join(dir, ringName)
	var f sign.File
	if rotate != "" || revoke != "" {
		b, err := os.ReadFile(ringPath)
		if err != nil {
			return err
		}
		if f, err = sign.ParseFile(b); err != nil {
			return err
		}
	}
	switch {
	case revoke != "":
		found := false
		for i := range f.Participants {
			for j := range f.Participants[i].Keys {
				if f.Participants[i].Keys[j].ID == revoke {
					f.Participants[i].Keys[j].Revoked, found = true, true
				}
			}
		}
		if !found {
			return fmt.Errorf("no key %q in %s", revoke, ringPath)
		}
	case rotate != "":
		found := false
		for i := range f.Participants {
			if f.Participants[i].ID == rotate {
				k, err := newKey(dir, rotate, len(f.Participants[i].Keys)+1)
				if err != nil {
					return err
				}
				f.Participants[i].Keys = append(f.Participants[i].Keys, k)
				found = true
			}
		}
		if !found {
			return fmt.Errorf("no participant %q in %s", rotate, ringPath)
		}
	default:
		if len(args) == 0 {
			return fmt.Errorf("name participants as id:role, roles are psp, switch, bank, backoffice")
		}
		if _, err := os.Stat(ringPath); err == nil {
			return fmt.Errorf("%s already exists; remove it to start over, or use -rotate", ringPath)
		}
		for _, a := range args {
			id, role, ok := strings.Cut(a, ":")
			al, known := allow[role]
			if !ok || id == "" || !known {
				return fmt.Errorf("%q: want id:role with role psp, switch, bank or backoffice", a)
			}
			k, err := newKey(dir, id, 1)
			if err != nil {
				return err
			}
			f.Participants = append(f.Participants, sign.FileParticipant{ID: id, Role: role, Allow: al, Keys: []sign.FileKey{k}})
		}
	}
	if _, err := sign.NewRing(f); err != nil { // check before writing
		return err
	}
	b, _ := json.MarshalIndent(f, "", "  ")
	if err := os.WriteFile(ringPath, append(b, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Println("wrote", ringPath)
	return nil
}

func newKey(dir, participant string, n int) (sign.FileKey, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return sign.FileKey{}, err
	}
	id := fmt.Sprintf("%s-%d", participant, n)
	path := filepath.Join(dir, id+".key")
	mode := os.FileMode(0o600)
	if devReadable {
		mode = 0o644
	}
	if err := os.WriteFile(path, []byte(sign.EncodePrivateKey(priv)+"\n"), mode); err != nil {
		return sign.FileKey{}, err
	}
	if err := os.Chmod(path, mode); err != nil { // WriteFile keeps the mode of an existing file
		return sign.FileKey{}, err
	}
	fmt.Println("wrote", path)
	return sign.FileKey{ID: id, PublicKey: stdB64(pub)}, nil
}
