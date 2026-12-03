package store

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Retention. Nothing the webhook writes ever expires by itself: every certificate
// goes in the ledger and every enrollment in the use records, so both grow for as
// long as the deployment runs. Two ways to keep them in check, both off unless
// asked for:
//
//   - Expiry by the datastore (OpenWith, Options.LedgerRetention): DynamoDB and
//     Firestore delete a record some time after a timestamp the store writes on it
//     (the "ttl" attribute, the "expire_at" field), as long as TTL is switched on
//     for that field in the datastore (aws-lite and gcp-lite do that). The deletes
//     are not instant (DynamoDB: typically within 48 hours) and Firestore bills
//     them as deletes.
//   - Prune, run by hand or from a schedule, for SQLite (which has no TTL) and for
//     anyone not using TTL.
//
// Neither may delete what the server still needs. /validate reads the ledger row
// of every certificate that has not expired, and enrollment is single use only
// while the use record outlives the phrase, so a record's expiry is never earlier
// than that need ends (see ledgerExpiry and useExpiry).

// RetentionMargin is the least time a record is kept after it stops being needed:
// slack for clock differences between machines and for deletes that lag.
const RetentionMargin = 7 * 24 * time.Hour

// Options configures OpenWith.
type Options struct {
	// LedgerRetention, if positive, makes ledger and use records expire: the
	// store writes an expiry time on each, which DynamoDB or Firestore use to
	// delete the record once TTL is enabled there. Zero (the default) writes
	// nothing, so nothing expires. Not available for SQLite.
	LedgerRetention time.Duration
}

// ValidateRetention checks that a retention is long enough: certificates are
// checked by /validate until they expire, so the ledger must keep a row at least
// the certificate lifetime, and a margin, after it is written.
func ValidateRetention(retention, certLifetime time.Duration) error {
	switch {
	case retention <= 0:
		return errors.New("the ledger retention must be positive")
	case certLifetime <= 0:
		return errors.New("a ledger retention needs the certificate lifetime (-cert-lifetime): it cannot be checked against nothing")
	case retention < certLifetime+RetentionMargin:
		return fmt.Errorf("the ledger retention (%s) must be at least the certificate lifetime (%s) plus %s, so %s: "+
			"/validate needs the ledger row of every certificate that has not expired, and a shorter retention would delete it while the certificate is still good",
			retention, certLifetime, RetentionMargin, certLifetime+RetentionMargin)
	}
	return nil
}

// retainer is implemented by the stores that can expire records.
type retainer interface{ setRetention(time.Duration) }

// OpenWith opens the store named by target (see Open) with options.
func OpenWith(target string, opt Options) (Store, error) {
	if opt.LedgerRetention < 0 {
		return nil, errors.New("the ledger retention must not be negative")
	}
	s, err := Open(target)
	if err != nil || opt.LedgerRetention == 0 {
		return s, err
	}
	r, ok := s.(retainer)
	if !ok {
		s.Close()
		return nil, errors.New("this database has no record expiry (a SQLite file does not): leave the ledger retention off and run the prune command now and then")
	}
	r.setRetention(opt.LedgerRetention)
	return s, nil
}

// ledgerExpiry is when a ledger row may be deleted: the retention after it was
// recorded, but never sooner than the margin after its certificate expires.
func ledgerExpiry(retention time.Duration, c Issued) time.Time {
	at := c.RecordedAt.Add(retention)
	if floor := c.NotAfter.Add(RetentionMargin); floor.After(at) {
		at = floor
	}
	return at
}

// useExpiry is when a use record may be deleted: the retention after the use, but
// never sooner than the margin after its phrase expires, because a use record is
// what stops a host enrolling twice with the same phrase while it is still valid.
func useExpiry(retention time.Duration, usedAt, phraseExpires time.Time) time.Time {
	at := usedAt.Add(retention)
	if floor := phraseExpires.Add(RetentionMargin); floor.After(at) {
		at = floor
	}
	return at
}

// pruner is implemented by every store: the two deletes Prune is built from.
type pruner interface {
	deleteIssued(ctx context.Context, serial string) error
	deleteUse(ctx context.Context, phraseID int64, host string) error
}

// PruneResult is what Prune removed (or, for a dry run, would remove).
type PruneResult struct {
	Ledger int // ledger rows of certificates that expired more than keep ago
	Uses   int // use records of phrases that are gone or expired or revoked more than keep ago
}

// Prune deletes ledger rows and use records that nothing needs any more. A ledger
// row is needed while its certificate is valid, and is kept for keep after that
// (the ledger is the audit trail of what was issued). A use record is needed while
// its phrase can still be used, and is kept for keep after the phrase expires or is
// revoked; a use whose phrase no longer exists is deleted. Phrases, pins and
// devices are never touched. With dryRun nothing is deleted.
func Prune(ctx context.Context, s Store, now time.Time, keep time.Duration, dryRun bool) (PruneResult, error) {
	var res PruneResult
	p, ok := s.(pruner)
	if !ok {
		return res, errors.New("this store cannot be pruned")
	}
	if keep < 0 {
		return res, errors.New("the time to keep must not be negative")
	}
	cutoff := now.Add(-keep)

	issued, err := s.ListIssued(ctx)
	if err != nil {
		return res, err
	}
	var stale []string
	for _, c := range issued {
		if c.NotAfter.Before(cutoff) {
			stale = append(stale, c.Serial)
		}
	}

	phrases, err := s.ListPhrases(ctx)
	if err != nil {
		return res, err
	}
	gone := map[int64]bool{} // phrases whose uses are no longer needed
	for _, ph := range phrases {
		end := ph.ExpiresAt
		if ph.RevokedAt != nil && ph.RevokedAt.Before(end) {
			end = *ph.RevokedAt
		}
		gone[ph.ID] = end.Before(cutoff)
	}
	uses, err := s.ListUses(ctx)
	if err != nil {
		return res, err
	}
	var staleUses []Use
	for _, u := range uses {
		if g, known := gone[u.PhraseID]; !known || g {
			staleUses = append(staleUses, u)
		}
	}

	res = PruneResult{Ledger: len(stale), Uses: len(staleUses)}
	if dryRun {
		return res, nil
	}
	if err := runParallel(ctx, len(stale), func(i int) error { return p.deleteIssued(ctx, stale[i]) }); err != nil {
		return res, err
	}
	err = runParallel(ctx, len(staleUses), func(i int) error {
		return p.deleteUse(ctx, staleUses[i].PhraseID, staleUses[i].Device)
	})
	return res, err
}
