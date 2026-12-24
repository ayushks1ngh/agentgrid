// Command mkuser makes a console credential: it prints a new random token once,
// and the entry to add to the users file (ADMIN_USERS_FILE), which holds only
// the token's SHA-256. With -token it hashes a token you chose (development).
package main

import (
	"crypto/rand"
	"encoding/base64"
	"flag"
	"fmt"
	"os"

	"github.com/ayushks1ngh/npci/backoffice/admin"
)

func main() {
	token := flag.String("token", "", "hash this token instead of making one (development only)")
	flag.Parse()
	if flag.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: mkuser [-token T] <id>")
		os.Exit(2)
	}
	id := flag.Arg(0)
	if *token == "" {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		*token = base64.RawURLEncoding.EncodeToString(b)
		fmt.Fprintf(os.Stderr, "token for %s (shown once): %s\n", id, *token)
	}
	e := admin.UserEntry{ID: id, TokenSHA256: admin.HashUserToken(*token)}
	if _, err := admin.NewUsers([]admin.UserEntry{e}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("{\"id\": %q, \"tokenSha256\": %q}\n", e.ID, e.TokenSHA256)
}
