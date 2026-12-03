// Package store is the webhook server's database: the enrollment phrases (each
// with an expiry), which host has used which phrase, the public key each host
// enrolled with (its "pin"), and a ledger of the certificates step-ca issued.
//
// Store is an interface with three implementations, chosen by the target string
// given to Open:
//
//	device-trust-webhook.db           SQLite file (also "sqlite:<path>")
//	firestore://PROJECT[/DATABASE]    Google Cloud Firestore
//	dynamodb://TABLE?region=REGION    Amazon DynamoDB
//
// SQLite suits a single VM with a persistent disk. The other two keep the
// server stateless, so it can run in containers that start and stop on demand.
// All three give the same guarantees; in particular Enroll is atomic, which is
// what makes a phrase single use.
//
// The phrases are stored in plaintext because the server has to recompute the
// per-device challenge from them; protect the store accordingly. The pins are the
// only record of which key each host enrolled with, so back it up: losing it
// means every host must enroll again.
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	// ErrNotFound is returned when a phrase does not exist.
	ErrNotFound = errors.New("not found")
	// ErrExists is returned when adding a phrase that already exists.
	ErrExists = errors.New("already exists")
)

// Phrase is an enrollment phrase and its lifetime.
type Phrase struct {
	ID        int64
	Phrase    string
	CreatedAt time.Time
	ExpiresAt time.Time
	RevokedAt *time.Time
	Uses      int // hosts that have enrolled with it
}

// Status reports "revoked", "expired" or "active" as of now.
func (p Phrase) Status(now time.Time) string {
	switch {
	case p.RevokedAt != nil:
		return "revoked"
	case !p.ExpiresAt.After(now):
		return "expired"
	default:
		return "active"
	}
}

// Use records that a host used a phrase to enroll.
type Use struct {
	PhraseID int64
	Device   string
	Txn      string
	UsedAt   time.Time
}

// Pin is the public key (PKIX DER) a host enrolled with.
type Pin struct {
	Host     string
	Key      []byte
	PhraseID int64
	SetAt    time.Time
}

// Issued is one certificate step-ca reported issuing, as recorded in the ledger.
// It holds public information only.
type Issued struct {
	Serial      string // lower-case hex of the certificate serial number
	Host        string
	Provisioner string
	Txn         string // the SCEP transaction ID
	NotBefore   time.Time
	NotAfter    time.Time
	KeySHA256   string // hex SHA-256 of the certificate's public key (PKIX DER)
	DNSNames    []string
	RecordedAt  time.Time
}

// Store is the webhook database.
type Store interface {
	// AddPhrase stores a new phrase that expires at expires and returns its ID.
	AddPhrase(ctx context.Context, phrase string, now, expires time.Time) (int64, error)
	// ListPhrases returns every phrase, oldest first.
	ListPhrases(ctx context.Context) ([]Phrase, error)
	// ActivePhrases returns the phrases that are neither revoked nor expired at now.
	// It is on the enrollment path, so it reads only the phrase records and never
	// grows with the number of devices, uses or certificates; Phrase.Uses is not
	// filled in (ListPhrases does that).
	ActivePhrases(ctx context.Context, now time.Time) ([]Phrase, error)
	// RevokePhrase invalidates a phrase immediately. Revoking twice is not an error.
	RevokePhrase(ctx context.Context, id int64, now time.Time) error

	// Enroll consumes a phrase for a host and pins the host's public key, and
	// reports whether the caller may go ahead. The first call for a (phrase, host)
	// pair succeeds. A later call succeeds only if it carries the same non-empty
	// SCEP transaction ID, so a client retrying the same enrollment is not locked
	// out by its own first attempt; any other call fails and changes nothing. The
	// use and the pin are written together.
	Enroll(ctx context.Context, phraseID int64, host, txn string, pubkey []byte, now time.Time) (bool, error)

	// PinFor returns the public key the host enrolled with.
	PinFor(ctx context.Context, host string) ([]byte, bool, error)
	// ListPins returns every pin, ordered by host.
	ListPins(ctx context.Context) ([]Pin, error)
	// ClearPin forgets a host's pinned key, so it must enroll again before it can
	// renew. It reports whether there was a pin.
	ClearPin(ctx context.Context, host string) (bool, error)

	// ListUses returns every recorded use, oldest first.
	ListUses(ctx context.Context) ([]Use, error)
	// ResetUses forgets a host's uses so it can enroll again with a phrase it has
	// already used (for example when issuance failed after the webhook allowed it).
	ResetUses(ctx context.Context, host string) (int64, error)

	// RecordIssued adds a certificate to the ledger. Recording the same serial
	// again replaces the entry.
	RecordIssued(ctx context.Context, c Issued) error
	// ListIssued returns the ledger, newest first.
	ListIssued(ctx context.Context) ([]Issued, error)
	// GetIssued returns the ledger entry for a serial (lower-case hex, no leading
	// zeros), and whether there is one.
	GetIssued(ctx context.Context, serial string) (Issued, bool, error)

	// The device list kept in the datastore, used instead of an allowlist file
	// when the server runs with -devices-from-store.
	Devices

	Close() error
}

// Open opens the store named by target; see the package comment for the forms.
func Open(target string) (Store, error) {
	switch {
	case strings.HasPrefix(target, "firestore://"):
		return openFirestore(target)
	case strings.HasPrefix(target, "dynamodb://"):
		return openDynamo(target)
	case strings.HasPrefix(target, "sqlite:"):
		return OpenSQLite(strings.TrimPrefix(target, "sqlite:"))
	case target == "":
		return nil, errors.New("database is empty")
	default:
		return OpenSQLite(target)
	}
}

func ts(t time.Time) int64     { return t.Unix() }
func fromTS(v int64) time.Time { return time.Unix(v, 0).UTC() }

func phraseNotFound(id int64) error { return fmt.Errorf("phrase %d: %w", id, ErrNotFound) }
