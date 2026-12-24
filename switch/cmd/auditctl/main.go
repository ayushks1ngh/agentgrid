// Command auditctl checks the audit ledger. It reads the chain and verifies it
// from the first record: consecutive sequence numbers, each record naming the
// hash of the one before it, and each hash matching its content. It changes
// nothing.
//
//	auditctl verify -postgres "$POSTGRES_URL"
//	auditctl verify -file /data/audit.log
//
// Exit status 0 means the chain is sound; 1 means it is broken or unreadable.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/ayushks1ngh/npci/core/audit"
	"github.com/ayushks1ngh/npci/switch/pgstore"
)

func main() {
	if len(os.Args) < 2 || os.Args[1] != "verify" {
		fmt.Fprintln(os.Stderr, "usage: auditctl verify (-postgres URL | -file PATH)")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	pgURL := fs.String("postgres", "", "Postgres URL of the cell's database")
	file := fs.String("file", "", "path of a file ledger")
	fs.Parse(os.Args[2:])
	if (*pgURL == "") == (*file == "") {
		fmt.Fprintln(os.Stderr, "give exactly one of -postgres and -file")
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	var store audit.Store
	if *file != "" {
		// OpenFile itself refuses a broken chain, which is the answer.
		f, err := audit.OpenFile(*file)
		if err != nil {
			fmt.Println("BROKEN:", err)
			os.Exit(1)
		}
		defer f.Close()
		store = f
	} else {
		pg, err := pgstore.Connect(ctx, *pgURL)
		if err != nil {
			fmt.Println("cannot reach the database:", err)
			os.Exit(1)
		}
		defer pg.Close()
		as := pg.Audit()
		defer as.Close()
		store = as
	}
	if err := audit.New(store, nil).VerifyAll(ctx); err != nil {
		fmt.Println("BROKEN:", err)
		os.Exit(1)
	}
	last, ok, err := store.Last(ctx)
	if err != nil {
		fmt.Println("cannot read the head:", err)
		os.Exit(1)
	}
	if !ok {
		fmt.Println("OK: the chain is empty")
		return
	}
	fmt.Printf("OK: %d records, head seq %d, hash %s\n", last.Seq, last.Seq, last.Hash)
}
