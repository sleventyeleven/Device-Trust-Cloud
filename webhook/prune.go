package main

import (
	"context"
	"fmt"
	"time"

	"github.com/sleventyeleven/Device-Trust-Cloud/webhook/internal/store"
)

// cmdPrune deletes ledger rows and use records that nothing needs any more. It is
// the way to bound their growth on SQLite, and for anyone not using the
// datastore's own expiry (-ledger-retention).
func cmdPrune(args []string, e env) error {
	fs := newFlags("prune", e)
	db := dbFlag(fs, e)
	keep := fs.Duration("older-than", 30*24*time.Hour, "keep a ledger row this long after its certificate expired, and a use record this long after its phrase expired or was revoked")
	dry := fs.Bool("dry-run", false, "count what would be deleted and delete nothing")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 || *keep < 0 {
		return usageErr(e, "usage: device-trust-webhook prune [-db target] [-older-than 720h] [-dry-run]")
	}
	st, err := store.Open(*db)
	if err != nil {
		return err
	}
	defer st.Close()
	res, err := store.Prune(context.Background(), st, time.Now(), *keep, *dry)
	if err != nil {
		return err
	}
	verb := "deleted"
	if *dry {
		verb = "would delete"
	}
	fmt.Fprintf(e.stdout, "%s %d ledger row(s) and %d use record(s)\n", verb, res.Ledger, res.Uses)
	return nil
}
